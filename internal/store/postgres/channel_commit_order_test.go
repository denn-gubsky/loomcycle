package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A channel reader's cursor is a (visible_at, id) position, and every read
// returns only what sorts after it. So a message that becomes visible at a
// position BEHIND a cursor some reader has already taken is never delivered to
// that reader. These tests hold one writer's transaction open — blocked on a
// row lock the test holds, after it has stamped its visible_at — while a
// reader reads past it, then let the writer commit and check the reader still
// gets the message.
//
// The writer used to stamp visible_at from NOW(), its transaction's START
// time, so anything that became visible later and committed first (another
// publish, a deferred message falling due) put a reader's cursor past it.

const lateCommitChannelScopeID = "x"

// lateWriterRace runs write while the test holds a row lock on lockID that
// write must wait for, calls between once write is blocked, lets a reader read
// from cursor, then releases write and reads again from where the reader got
// to. It returns every message the reader saw across both reads.
func lateWriterRace(t *testing.T, s *Store, ch, lockID, cursor string, write func() error, between func()) []store.ChannelMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	blocker, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("blocker begin: %v", err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	var blockerPID int
	if err := blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatalf("blocker pid: %v", err)
	}
	if _, err := blocker.Exec(ctx, `SELECT 1 FROM channel_messages WHERE id = $1 FOR UPDATE`, lockID); err != nil {
		t.Fatalf("blocker lock: %v", err)
	}

	writeErr := make(chan error, 1)
	go func() { writeErr <- write() }()
	writerPID := waitBlockedBy(t, s, blockerPID)

	between()

	type readResult struct {
		msgs []store.ChannelMessage
		next string
		err  error
	}
	readDone := make(chan readResult, 1)
	go func() {
		msgs, next, err := s.ChannelSubscribe(ctx, "", ch, store.MemoryScopeAgent, lateCommitChannelScopeID, cursor, 100)
		readDone <- readResult{msgs, next, err}
	}()

	// Let the reader either finish (it read past the open writer) or wait
	// behind it; release the writer only then, so both outcomes are tested.
	var first readResult
	readerFinished := false
	for deadline := time.Now().Add(20 * time.Second); ; {
		select {
		case first = <-readDone:
			readerFinished = true
		default:
		}
		if readerFinished || blockedBy(t, s, writerPID) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reader neither returned nor waited behind the open writer")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := blocker.Rollback(ctx); err != nil {
		t.Fatalf("blocker release: %v", err)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("write: %v", err)
	}
	if !readerFinished {
		first = <-readDone
	}
	if first.err != nil {
		t.Fatalf("first read: %v", first.err)
	}
	next := first.next
	if next == "" {
		next = cursor
	}
	rest, _, err := s.ChannelSubscribe(ctx, "", ch, store.MemoryScopeAgent, lateCommitChannelScopeID, next, 100)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	return append(first.msgs, rest...)
}

// waitBlockedBy returns the pid of the session waiting on a lock blockerPID
// holds.
func waitBlockedBy(t *testing.T, s *Store, blockerPID int) int {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var pid int
		err := s.pool.QueryRow(context.Background(),
			`SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)) LIMIT 1`, blockerPID).Scan(&pid)
		if err == nil {
			return pid
		}
	}
	t.Fatal("writer never waited on the test's row lock")
	return 0
}

// blockedBy reports whether any session waits on a lock pid holds.
func blockedBy(t *testing.T, s *Store, pid int) bool {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&n); err != nil {
		t.Fatalf("blocked-by probe: %v", err)
	}
	return n > 0
}

func publishLC(t *testing.T, s *Store, ch, payload string, visibleAt time.Time, maxMessages int) string {
	t.Helper()
	id, _, err := s.ChannelPublish(context.Background(), store.ChannelMessage{
		Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: lateCommitChannelScopeID,
		Payload: json.RawMessage(payload), VisibleAt: visibleAt,
	}, maxMessages)
	if err != nil {
		t.Fatalf("publish %s: %v", payload, err)
	}
	return id
}

func assertDelivered(t *testing.T, got []store.ChannelMessage, want ...string) {
	t.Helper()
	seen := map[string]bool{}
	for _, m := range got {
		seen[m.ID] = true
	}
	for _, id := range want {
		if !seen[id] {
			t.Errorf("message %s was never delivered to the reader (got %d message(s))", id, len(got))
		}
	}
}

// A publish whose transaction is still open when a later publish commits and
// a reader reads past that one is still delivered once it commits.
func TestChannelPublish_CommittedLateIsNotSkippedByCursorReader(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	const ch = "late-publish"

	// The slow publish trims to one message, so it must delete m0 — the row
	// the test locks — and waits there with its row already inserted.
	m0 := publishLC(t, s, ch, `"m0"`, time.Time{}, 0)
	_, cursor, err := s.ChannelSubscribe(context.Background(), "", ch, store.MemoryScopeAgent, lateCommitChannelScopeID, "", 100)
	if err != nil {
		t.Fatalf("seed read: %v", err)
	}
	var slowID string
	got := lateWriterRace(t, s, ch, m0, cursor,
		func() error {
			id, _, err := s.ChannelPublish(context.Background(), store.ChannelMessage{
				Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: lateCommitChannelScopeID,
				Payload: json.RawMessage(`"slow"`),
			}, 1)
			slowID = id
			return err
		},
		func() { publishLC(t, s, ch, `"fast"`, time.Time{}, 0) },
	)
	assertDelivered(t, got, slowID)
}

// A release whose transaction is still open when a publish commits and a
// reader reads past it still delivers the released message.
func TestChannelRelease_CommittedLateIsNotSkippedByCursorReader(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	const ch = "late-release"

	held := publishLC(t, s, ch, `"held"`, store.ChannelHeldVisibleAt(), 0)
	got := lateWriterRace(t, s, ch, held, "",
		func() error {
			_, _, err := s.ChannelRelease(context.Background(), "", ch, store.MemoryScopeAgent, lateCommitChannelScopeID, 1)
			return err
		},
		func() { publishLC(t, s, ch, `"fast"`, time.Time{}, 0) },
	)
	assertDelivered(t, got, held)
}

// A hook chain's release whose transaction is still open when a publish
// commits and a reader reads past it still delivers the released message.
func TestChannelReleaseHookHeld_CommittedLateIsNotSkippedByCursorReader(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	const ch = "late-hook-release"

	hooked := publishLC(t, s, ch, `"hooked"`, store.ChannelHookHeldVisibleAt(), 0)
	now := time.Now()
	work, err := s.ChannelHookClaim(context.Background(), "w", now, now.Add(time.Hour), 10, store.ChannelHookShare{})
	if err != nil || len(work) != 1 {
		t.Fatalf("claim: %v (%d claimed)", err, len(work))
	}
	key := store.ChannelMessageKey{Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: lateCommitChannelScopeID, ID: hooked}
	got := lateWriterRace(t, s, ch, hooked, "",
		func() error {
			ok, err := s.ChannelReleaseHookHeld(context.Background(), key, work[0].Lease, nil, time.Time{})
			if err == nil && !ok {
				t.Error("hook release did not take the message")
			}
			return err
		},
		func() { publishLC(t, s, ch, `"fast"`, time.Time{}, 0) },
	)
	assertDelivered(t, got, hooked)
}

// A message another worker is deciding while its lease is taken over is not
// handed out again. The decision ends the message and then deletes its lease;
// a claim that waited for that lease found none and took the message it had
// seen as held, so its hooks ran a second time.
func TestChannelHookClaim_LeavesAMessageBeingDecided(t *testing.T) {
	for name, decide := range map[string]func(*Store, store.ChannelMessageKey, string) (bool, error){
		"released": func(s *Store, key store.ChannelMessageKey, lease string) (bool, error) {
			return s.ChannelReleaseHookHeld(context.Background(), key, lease, nil, time.Time{})
		},
		"dropped": func(s *Store, key store.ChannelMessageKey, lease string) (bool, error) {
			return s.ChannelDropHookHeld(context.Background(), key, lease)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fix := freshSchema(t, pgDSNFromEnv(t))
			defer fix.cleanup()
			s := fix.store.(*Store)
			ctx := context.Background()
			key := store.ChannelMessageKey{Channel: "decided", Scope: store.MemoryScopeAgent, ScopeID: lateCommitChannelScopeID}
			key.ID = publishLC(t, s, key.Channel, `"m"`, store.ChannelHookHeldVisibleAt(), 0)
			now := time.Now()
			work, err := s.ChannelHookClaim(ctx, "w1", now, now.Add(time.Minute), 10, store.ChannelHookShare{})
			if err != nil || len(work) != 1 {
				t.Fatalf("first claim: %v (%d claimed)", err, len(work))
			}

			// Holding the lease's row stops the decision between its two writes.
			tx, err := s.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			var pid int
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM channel_hook_state WHERE id = $1 FOR UPDATE`, key.ID).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			decided := make(chan error, 1)
			go func() {
				ok, err := decide(s, key, work[0].Lease)
				if err == nil && !ok {
					err = errors.New("the decision did not take the message")
				}
				decided <- err
			}()
			decider := waitBlockedBy(t, s, pid)

			type claimed struct {
				work []store.ChannelHookWork
				err  error
			}
			second := make(chan claimed, 1)
			go func() {
				later := now.Add(2 * time.Minute) // past the first lease
				w, err := s.ChannelHookClaim(ctx, "w2", later, later.Add(time.Minute), 10, store.ChannelHookShare{})
				second <- claimed{w, err}
			}()
			var got claimed
			returned := false
			for deadline := time.Now().Add(20 * time.Second); !returned && !blockedBy(t, s, decider); {
				select {
				case got = <-second:
					returned = true
				case <-time.After(5 * time.Millisecond):
				}
				if time.Now().After(deadline) {
					t.Fatal("the second claim neither returned nor waited")
				}
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-decided; err != nil {
				t.Fatalf("decide: %v", err)
			}
			if !returned {
				got = <-second
			}
			if got.err != nil || len(got.work) != 0 {
				t.Errorf("second claim took %d messages (%v), want none: it was being decided", len(got.work), got.err)
			}
		})
	}
}

// A publish whose transaction is still open when a deferred message falls due
// and a reader reads that one is still delivered once it commits.
func TestChannelPublish_CommittedAfterDeferredFallsDueIsNotSkipped(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	const ch = "late-vs-deferred"
	ctx := context.Background()

	m0 := publishLC(t, s, ch, `"m0"`, time.Time{}, 0)
	_, cursor, err := s.ChannelSubscribe(ctx, "", ch, store.MemoryScopeAgent, lateCommitChannelScopeID, "", 100)
	if err != nil {
		t.Fatalf("seed read: %v", err)
	}
	var due time.Time
	if err := s.pool.QueryRow(ctx, `SELECT clock_timestamp() + interval '1 second'`).Scan(&due); err != nil {
		t.Fatalf("server clock: %v", err)
	}
	deferred := publishLC(t, s, ch, `"deferred"`, due, 0)

	var slowID string
	got := lateWriterRace(t, s, ch, m0, cursor,
		func() error {
			// Trims to one: the deferred message is the newest position, so
			// the trim keeps it and must delete m0, which the test holds.
			id, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
				Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: lateCommitChannelScopeID,
				Payload: json.RawMessage(`"slow"`),
			}, 1)
			slowID = id
			return err
		},
		func() {
			for {
				var passed bool
				if err := s.pool.QueryRow(ctx, `SELECT NOW() > $1`, due).Scan(&passed); err != nil {
					t.Fatalf("server clock: %v", err)
				}
				if passed {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		},
	)
	assertDelivered(t, got, slowID, deferred)
}
