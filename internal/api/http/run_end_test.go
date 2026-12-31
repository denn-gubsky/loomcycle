package http

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// liveRunCtx registers runID as live on srv, under agent "hb-test", and
// returns the ctx its loop would run under.
func liveRunCtx(t *testing.T, srv *Server, agentID, runID, parentAgentID string) context.Context {
	t.Helper()
	if srv.cancelReg == nil {
		srv.cancelReg = cancel.NewRegistry()
	}
	ctx, stop := context.WithCancelCause(context.Background())
	t.Cleanup(func() { stop(nil) })
	if _, err := srv.cancelReg.Register(cancel.Entry{AgentID: agentID, RunID: runID, ParentAgentID: parentAgentID}, stop); err != nil {
		t.Fatal(err)
	}
	return ctx
}

// A run another replica declared dead is stopped by its own next heartbeat,
// with its sub-agents, and says why.
func TestMakeHeartbeat_StopsARunSomethingElseEnded(t *testing.T) {
	srv, _, runID, cleanup := makeHeartbeatTestServer(t)
	defer cleanup()
	runCtx := liveRunCtx(t, srv, "hb-test", runID, "")
	childCtx := liveRunCtx(t, srv, "child", "r_child", "hb-test")
	otherCtx := liveRunCtx(t, srv, "other", "r_other", "")
	hb := srv.makeHeartbeat(runID)

	hb()
	if runCtx.Err() != nil {
		t.Fatal("a heartbeat of a running run cancelled it")
	}

	if err := srv.store.FinishRun(context.Background(), runID, store.RunFailed, "replica_died", store.Usage{}, "owner replica died"); err != nil {
		t.Fatal(err)
	}
	hb()
	if cause := context.Cause(runCtx); cause == nil || !strings.Contains(cause.Error(), "owner replica died") {
		t.Errorf("cause = %v, want the run cancelled naming what its row says", cause)
	}
	if childCtx.Err() == nil {
		t.Error("the run's sub-agent goes on")
	}
	if otherCtx.Err() != nil {
		t.Error("another run was cancelled")
	}
}

// The heartbeat that overlaps the run's own ending does not cancel it.
func TestMakeHeartbeat_LeavesARunThisProcessEnded(t *testing.T) {
	srv, _, runID, cleanup := makeHeartbeatTestServer(t)
	defer cleanup()
	runCtx := liveRunCtx(t, srv, "hb-test", runID, "")
	hb := srv.makeHeartbeat(runID)

	srv.writeRunEnd(runEnd{runID: runID, status: store.RunCompleted, stopReason: "end_turn"})
	hb()
	if runCtx.Err() != nil {
		t.Errorf("cancelled by its own end: %v", context.Cause(runCtx))
	}
}

// A walk is stopped through its own registry.
func TestMakeHeartbeat_StopsAWalkSomethingElseEnded(t *testing.T) {
	srv, _, runID, cleanup := makeHeartbeatTestServer(t)
	defer cleanup()
	walkCtx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	srv.walks.add(runID, "s", runStateMeta{}, stop)
	hb := srv.makeHeartbeat(runID)
	if err := srv.store.FinishRun(context.Background(), runID, store.RunFailed, "", store.Usage{}, "heartbeat timeout"); err != nil {
		t.Fatal(err)
	}
	hb()
	if walkCtx.Err() == nil {
		t.Error("the walk goes on")
	}
}

// failingEndStore fails the first fails terminal writes.
type failingEndStore struct {
	store.Store
	fails    int64
	tries    atomic.Int64
	onFail   func()
	costRead time.Time // the deadline the cost summary had
	written  time.Time // the deadline the terminal write had
}

func (f *failingEndStore) RunCostSummary(ctx context.Context, runID string) (float64, string, bool, error) {
	f.costRead, _ = ctx.Deadline()
	time.Sleep(5 * time.Millisecond)
	return f.Store.RunCostSummary(ctx, runID)
}

func (f *failingEndStore) FinishRun(ctx context.Context, runID string, status store.RunStatus, stopReason string, usage store.Usage, errMsg string) error {
	f.written, _ = ctx.Deadline()
	if f.tries.Add(1) <= f.fails {
		if f.onFail != nil {
			f.onFail()
		}
		return errors.New("the database is failing over")
	}
	return f.Store.FinishRun(ctx, runID, status, stopReason, usage, errMsg)
}

func failingEndServer(t *testing.T, fails int64) (*Server, *failingEndStore, string) {
	t.Helper()
	srv, _, runID, cleanup := makeHeartbeatTestServer(t)
	t.Cleanup(cleanup)
	st := &failingEndStore{Store: srv.store, fails: fails}
	srv.store = st
	srv.runEndRetryFirst = time.Millisecond
	return srv, st, runID
}

func waitRunEnds(t *testing.T, srv *Server) {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	if err := srv.WaitDetached(ctx); err != nil {
		t.Fatalf("the background write did not end: %v", err)
	}
}

// A run whose terminal write fails reads completed, with its answer, once the
// store is back.
func TestWriteRunEnd_IsTriedAgainAfterAFailure(t *testing.T) {
	srv, st, runID := failingEndServer(t, 3)
	srv.writeRunEnd(runEnd{
		runID: runID, status: store.RunCompleted, stopReason: "end_turn", costed: true,
		usage: store.Usage{OutputTokens: 7, Result: []byte(`{"text":"the answer"}`)},
	})
	waitRunEnds(t, srv)

	run, err := srv.store.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.RunCompleted || run.StopReason != "end_turn" || !strings.Contains(string(run.Result), "the answer") {
		t.Errorf("run = %s / %q / %s, want completed with its answer", run.Status, run.StopReason, run.Result)
	}
	if got := st.tries.Load(); got != 4 {
		t.Errorf("tries = %d, want 4", got)
	}
	if !st.written.After(st.costRead) {
		t.Error("the write shares the cost summary's deadline, so a slow summary spends its time")
	}
}

// A run something else ended while the write was failing keeps that end.
func TestWriteRunEnd_ARetryDoesNotReplaceAnotherEnd(t *testing.T) {
	srv, st, runID := failingEndServer(t, 1)
	st.onFail = func() {
		if err := st.Store.FinishRun(context.Background(), runID, store.RunCancelled, "stopped", store.Usage{}, ""); err != nil {
			t.Error(err)
		}
	}
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer slog.SetDefault(prev)
	srv.writeRunEnd(runEnd{runID: runID, status: store.RunCompleted, stopReason: "end_turn"})
	waitRunEnds(t, srv)
	run, err := srv.store.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.RunCancelled {
		t.Errorf("status = %s, want the cancel kept", run.Status)
	}
	if out := logs.String(); !strings.Contains(out, "came too late") || strings.Contains(out, "was written after a retry") {
		t.Errorf("the log must say the answer was not recorded:\n%s", out)
	}
}

// The retries end: a store that stays away does not hold a goroutine for ever.
func TestWriteRunEnd_GivesUpInTheEnd(t *testing.T) {
	srv, st, runID := failingEndServer(t, 1<<40)
	srv.runEndRetryFor = 20 * time.Millisecond
	srv.writeRunEnd(runEnd{runID: runID, status: store.RunCompleted})
	waitRunEnds(t, srv)
	if got := st.tries.Load(); got < 2 {
		t.Errorf("tries = %d, want at least one retry", got)
	}
}
