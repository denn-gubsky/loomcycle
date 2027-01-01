package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// testSnapshotReadStopsAtACheckError: each checked bulk reader hands every row
// to the check in order, and the check's first error ends the read and is the
// error returned.
func testSnapshotReadStopsAtACheckError(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now().UTC()
	sess, err := s.CreateSession(ctx, "acme", "a", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{TenantID: "acme", UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		key := fmt.Sprintf("k%d", i)
		if err := s.MemorySet(ctx, "acme", store.MemoryScopeUser, "alice", key, json.RawMessage(`1`), 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SnapshotRestoreMemoryPrevious(ctx, store.MemoryPreviousSnapshotEntry{TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "alice",
			MemoryPrevious: store.MemoryPrevious{Key: key, Value: json.RawMessage(`1`), CreatedAt: now, UpdatedAt: now, ReplacedAt: now}}); err != nil {
			t.Fatal(err)
		}
		if err := s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{ID: key, TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "alice", Payload: json.RawMessage(`{"messages":[]}`)}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: "c", TenantID: "acme", Scope: store.MemoryScopeGlobal, Payload: json.RawMessage(`1`)}, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.EvaluationSubmit(ctx, store.EvaluationRow{EvalID: key, RunID: run.ID, Score: 1, EmitterRole: "external"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SnapshotRestoreDirent(ctx, store.DirentRow{TenantID: "acme", Scope: "user", ScopeID: "alice", ParentPath: "/", Name: key, Kind: "document"}); err != nil {
			t.Fatal(err)
		}
	}
	checkedRead(t, "memory", ctx, s.SnapshotReadMemory)
	checkedRead(t, "memory_prev", ctx, s.SnapshotReadMemoryPrevious)
	checkedRead(t, "memory_pending", ctx, s.SnapshotReadMemoryPending)
	checkedRead(t, "channel_messages", ctx, s.SnapshotReadChannelMessages)
	checkedRead(t, "evaluations", ctx, s.SnapshotReadEvaluations)
	checkedRead(t, "dirents", ctx, s.SnapshotReadDirents)
	for i := range 3 {
		q, err := s.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: fmt.Sprintf("a_check%d", i), TenantID: "acme", UserID: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetQueuedInput(ctx, q.ID, json.RawMessage(`{"n":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	checkedRead(t, "queued_runs", ctx, func(ctx context.Context, check ...func(store.QueuedRun) error) ([]store.QueuedRun, error) {
		for _, c := range check {
			check = []func(store.QueuedRun) error{func(q store.QueuedRun) error {
				if q.Run.ID == "" || len(q.Input) == 0 {
					t.Errorf("queued_runs: the check was given run %q and %d bytes of input, want both", q.Run.ID, len(q.Input))
				}
				return c(q)
			}}
		}
		return s.ListQueuedRuns(ctx, "", time.Now().Add(time.Second), check...)
	})
}

func checkedRead[R any](t *testing.T, name string, ctx context.Context, read func(context.Context, ...func(R) error) ([]R, error)) {
	t.Helper()
	all, err := read(ctx)
	if err != nil || len(all) < 3 {
		t.Fatalf("%s: read %d rows, err %v; want 3 or more", name, len(all), err)
	}
	stop, seen := errors.New("stop"), 0
	rows, err := read(ctx, func(R) error {
		if seen++; seen == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || rows != nil || seen != 2 {
		t.Errorf("%s: a check failing on row 2 gave %d rows, err %v after %d rows; want its error and no more rows read", name, len(rows), err, seen)
	}
}
