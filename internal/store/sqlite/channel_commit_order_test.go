package sqlite

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A channel reader's cursor is a (visible_at, id) position, and every read
// returns only what sorts after it. A publish or release used to stamp
// visible_at from the clock BEFORE it had SQLite's write lock, so while it
// waited for the lock a deferred message could fall due, a reader could read
// that one and move its cursor past the waiting write, which then committed
// behind the cursor and was never delivered.
//
// lateWriteVsDeferred holds SQLite's write lock on another connection so write
// waits (busy_timeout) with its row not yet written, lets a deferred message
// fall due and a reader read, then releases write and checks the reader got
// both. write returns the id of the message it makes readable.
func lateWriteVsDeferred(t *testing.T, s *Store, ch string, write func(context.Context) (string, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sub := func(cursor string) ([]store.ChannelMessage, string) {
		t.Helper()
		msgs, next, err := s.ChannelSubscribe(ctx, "", ch, store.MemoryScopeAgent, "x", cursor, 100)
		if err != nil {
			t.Fatalf("subscribe: %v", err)
		}
		return msgs, next
	}

	due := time.Now().Add(300 * time.Millisecond)
	deferred, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`"deferred"`), VisibleAt: due,
	}, 0)
	if err != nil {
		t.Fatalf("publish deferred: %v", err)
	}

	blocker, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatalf("blocker conn: %v", err)
	}
	defer func() { _ = blocker.Close() }()
	if _, err := blocker.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("blocker begin: %v", err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			if _, err := blocker.ExecContext(context.Background(), "ROLLBACK"); err != nil {
				t.Fatalf("blocker release: %v", err)
			}
		}
	}
	defer release()

	type pub struct {
		id  string
		err error
	}
	slow := make(chan pub, 1)
	go func() {
		id, err := write(ctx)
		slow <- pub{id, err}
	}()
	// The write is now waiting for the write lock; let the deferred
	// message fall due while it does.
	time.Sleep(time.Until(due) + 100*time.Millisecond)

	type read struct {
		msgs []store.ChannelMessage
		next string
	}
	readDone := make(chan read, 1)
	go func() {
		msgs, next := sub("")
		readDone <- read{msgs, next}
	}()
	// Either the reader returns now (it read past the waiting publish) or it
	// waits for that publish to commit; release the lock either way.
	var first read
	gotFirst := false
	select {
	case first = <-readDone:
		gotFirst = true
	case <-time.After(500 * time.Millisecond):
	}
	release()
	p := <-slow
	if p.err != nil {
		t.Fatalf("write: %v", p.err)
	}
	if !gotFirst {
		first = <-readDone
	}

	next := first.next
	rest, _ := sub(next)
	seen := map[string]bool{}
	for _, m := range append(first.msgs, rest...) {
		seen[m.ID] = true
	}
	for _, id := range []string{p.id, deferred} {
		if !seen[id] {
			t.Errorf("message %s was never delivered to the reader (first read %d, second %d)", id, len(first.msgs), len(rest))
		}
	}
}

func TestChannelPublish_CommittedAfterDeferredFallsDueIsNotSkipped(t *testing.T) {
	s := newTestStore(t)
	lateWriteVsDeferred(t, s, "late-publish", func(ctx context.Context) (string, error) {
		id, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: "late-publish", Scope: store.MemoryScopeAgent, ScopeID: "x",
			Payload: json.RawMessage(`"slow"`),
		}, 0)
		return id, err
	})
}

func TestChannelRelease_CommittedAfterDeferredFallsDueIsNotSkipped(t *testing.T) {
	s := newTestStore(t)
	const ch = "late-release"
	held, _, err := s.ChannelPublish(context.Background(), store.ChannelMessage{
		Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`"held"`), VisibleAt: store.ChannelHeldVisibleAt(),
	}, 0)
	if err != nil {
		t.Fatalf("publish held: %v", err)
	}
	lateWriteVsDeferred(t, s, ch, func(ctx context.Context) (string, error) {
		_, _, err := s.ChannelRelease(ctx, "", ch, store.MemoryScopeAgent, "x", 1)
		return held, err
	})
}

func TestChannelReleaseHookHeld_CommittedAfterDeferredFallsDueIsNotSkipped(t *testing.T) {
	s := newTestStore(t)
	const ch = "late-hook-release"
	ctx := context.Background()
	hooked, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`"hooked"`), VisibleAt: store.ChannelHookHeldVisibleAt(),
	}, 0)
	if err != nil {
		t.Fatalf("publish hooked: %v", err)
	}
	now := time.Now()
	work, err := s.ChannelHookClaim(ctx, "w", now, now.Add(time.Hour), 10, store.ChannelHookShare{})
	if err != nil || len(work) != 1 {
		t.Fatalf("claim: %v (%d claimed)", err, len(work))
	}
	key := store.ChannelMessageKey{Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: "x", ID: hooked}
	lateWriteVsDeferred(t, s, ch, func(ctx context.Context) (string, error) {
		ok, err := s.ChannelReleaseHookHeld(ctx, key, work[0].Lease, nil, time.Time{})
		if err == nil && !ok {
			t.Error("hook release did not take the message")
		}
		return hooked, err
	})
}
