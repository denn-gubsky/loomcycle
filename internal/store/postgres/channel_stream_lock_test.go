package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The same channel, scope and scope id in two tenants are two streams with
// two locks: one tenant's reads must not hold back another tenant's writes.
func TestChannelStreamLockKey_DiffersAcrossTenants(t *testing.T) {
	for _, scope := range []store.MemoryScope{store.MemoryScopeGlobal, store.MemoryScopeAgent, store.MemoryScopeUser} {
		a := channelStreamLockKey("tenant-a", "jobs", scope, "x")
		b := channelStreamLockKey("tenant-b", "jobs", scope, "x")
		if a == b {
			t.Errorf("scope %s: tenants a and b share stream lock %v", scope, a)
		}
		if op := channelStreamLockKey(store.ChannelOperatorTenant, "jobs", scope, "x"); op == a {
			t.Errorf("scope %s: the operator layer shares tenant a's stream lock %v", scope, a)
		}
	}
}

// Moving bytes across a field boundary names a different stream, so it must
// give a different key: the encoding is length-prefixed, not concatenated.
func TestChannelStreamLockKey_FieldBoundariesAreUnambiguous(t *testing.T) {
	type stream struct{ tenant, channel, scope, scopeID string }
	pairs := []struct{ a, b stream }{
		{stream{"a", "bc", "agent", "x"}, stream{"ab", "c", "agent", "x"}},
		{stream{"t", "ch", "agent", "x"}, stream{"t", "cha", "gent", "x"}},
		{stream{"t", "ch", "agent", "x"}, stream{"t", "c", "hagent", "x"}},
		{stream{"t", "ch", "agen", "tx"}, stream{"t", "ch", "agent", "x"}},
		{stream{"t\x00", "ch", "agent", "x"}, stream{"t", "\x00ch", "agent", "x"}},
		{stream{"t\x1f", "ch", "agent", "x"}, stream{"t", "\x1fch", "agent", "x"}},
		{stream{"", "tch", "agent", "x"}, stream{"t", "ch", "agent", "x"}},
		{stream{"t", "ch", "agent", ""}, stream{"t", "ch", "", "agent"}},
	}
	for _, p := range pairs {
		ka := channelStreamLockKey(p.a.tenant, p.a.channel, store.MemoryScope(p.a.scope), p.a.scopeID)
		kb := channelStreamLockKey(p.b.tenant, p.b.channel, store.MemoryScope(p.b.scope), p.b.scopeID)
		if ka == kb {
			t.Errorf("%q and %q take the same stream lock %v", p.a, p.b, ka)
		}
	}
}

// The stream locks use Postgres's two-int4 advisory form, a keyspace apart
// from the single-bigint form. That only keeps them clear of every other
// advisory lock while no other code uses the two-int4 form; this scans the
// tree for any advisory call with two arguments outside the channel stream
// lock.
func TestAdvisoryLocks_OnlyChannelStreamUsesTheTwoKeyForm(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repo root not found at %s: %v", root, err)
	}
	call := regexp.MustCompile(`pg_(?:try_)?advisory_(?:xact_)?(?:lock|unlock)(?:_shared)?\s*\(`)
	const own = "internal/store/postgres/channel_stream_lock.go"
	calls, ownTwoKey := 0, 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", ".claude":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, "_test.go") || !(strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".sql")) {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		for _, loc := range call.FindAllIndex(src, -1) {
			calls++
			if topLevelArgs(src[loc[1]:]) < 2 {
				continue
			}
			if rel == own {
				ownTwoKey++
				continue
			}
			line := 1 + bytes.Count(src[:loc[0]], []byte("\n"))
			t.Errorf("%s:%d uses the two-key advisory form, which the channel stream locks own; "+
				"use the single-bigint form or give the two-key space a class split", rel, line)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls < 10 || ownTwoKey == 0 {
		t.Fatalf("scan found %d advisory calls, %d two-key ones in %s: the scan is broken", calls, ownTwoKey, own)
	}
}

// topLevelArgs counts the arguments of the call whose text starts just after
// its opening parenthesis.
func topLevelArgs(src []byte) int {
	depth, args, empty := 0, 1, true
	for _, c := range src {
		switch c {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				if empty {
					return 0
				}
				return args
			}
			depth--
		case ',':
			if depth == 0 {
				args++
			}
		}
		if c != ' ' {
			empty = false
		}
	}
	return args
}

// A read queued behind a writer that is stuck gives up within the read lock
// timeout with ErrChannelBusy, so the writers queued behind the read go on;
// after the stuck writer commits, a read gets everything.
func TestChannelRead_ReturnsBusyBehindAStuckWriterAndLosesNothing(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	s.channelReadLockTimeout = 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const ch = "busy-read"

	m0 := publishLC(t, s, ch, `"m0"`, time.Time{}, 0)
	_, cursor, err := s.ChannelSubscribe(ctx, "", ch, store.MemoryScopeAgent, lateCommitChannelScopeID, "", 100)
	if err != nil {
		t.Fatalf("seed read: %v", err)
	}

	blocker, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("blocker begin: %v", err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	var blockerPID int
	if err := blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatalf("blocker pid: %v", err)
	}
	if _, err := blocker.Exec(ctx, `SELECT 1 FROM channel_messages WHERE id = $1 FOR UPDATE`, m0); err != nil {
		t.Fatalf("blocker lock: %v", err)
	}
	type pub struct {
		id  string
		err error
	}
	stuck := make(chan pub, 1)
	go func() {
		// Trims to one, so it must delete m0, which the test holds: it waits
		// holding the stream's shared lock with its row inserted.
		id, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: lateCommitChannelScopeID,
			Payload: json.RawMessage(`"stuck"`),
		}, 1)
		stuck <- pub{id, err}
	}()
	waitBlockedBy(t, s, blockerPID)

	start := time.Now()
	_, _, err = s.ChannelSubscribe(ctx, "", ch, store.MemoryScopeAgent, lateCommitChannelScopeID, cursor, 100)
	elapsed := time.Since(start)
	if !errors.Is(err, store.ErrChannelBusy) {
		t.Fatalf("read behind a stuck writer: got %v, want ErrChannelBusy", err)
	}
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && elapsed > 5*time.Second {
		t.Errorf("busy read took %v with a 300ms lock timeout", elapsed)
	}

	// With the read gone from the queue, another publish to the stream goes
	// through while the stuck writer still holds its shared lock.
	other := publishLC(t, s, ch, `"other"`, time.Time{}, 0)

	if err := blocker.Rollback(ctx); err != nil {
		t.Fatalf("blocker release: %v", err)
	}
	p := <-stuck
	if p.err != nil {
		t.Fatalf("stuck publish: %v", p.err)
	}
	got, _, err := s.ChannelSubscribe(ctx, "", ch, store.MemoryScopeAgent, lateCommitChannelScopeID, cursor, 100)
	if err != nil {
		t.Fatalf("read after the writer committed: %v", err)
	}
	assertDelivered(t, got, p.id, other)
}
