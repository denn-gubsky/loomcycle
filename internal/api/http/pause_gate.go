package http

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/pause"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

var (
	_ loop.IdlePauser      = (*pauseGate)(nil)
	_ loop.ToolInterrupter = (*pauseGate)(nil)
)

// pauseGate is the per-run loop.PauseGate implementation (RFC X / F41). It
// wraps the runtime pause Manager + store so the loop can cooperatively park
// at an iteration boundary when a runtime-wide pause is in effect, keeping
// loop.go free of pause/store imports.
type pauseGate struct {
	mgr   *pause.Manager
	store store.Store
	runID string
	// saveClock persists a parking run's clock state (Server.recordRunClock);
	// nil skips it.
	saveClock func(ctx context.Context, runID string, st providers.RunClockState) error
}

// pauseStatePersistTimeout bounds the store write that records a run's
// pause_state. The write rides a non-cancellable ctx (it must land even if the
// run's own ctx is racing cancellation), so a deadline prevents a wedged store
// from blocking park/unpark forever.
const pauseStatePersistTimeout = 5 * time.Second

// PauseRequested reports whether a runtime pause is in effect — the loop's
// cheap top-of-iteration check. State() is the hot-path-safe accessor
// (lock-free in single-replica mode, 1s-cached in cluster mode).
func (g *pauseGate) PauseRequested() bool {
	return g.mgr != nil && !g.mgr.State().AcceptsNewRuns()
}

// PauseCh returns the channel closed when a pause is declared (RFC X Phase 3).
// The Agent tool's parallel_spawn watcher selects on it to park the fan-out
// parent mid-tool-call. A fresh channel is allocated each Resume, so callers
// must re-fetch it per wait cycle. Returns a nil channel (blocks forever) when
// the manager is unset — the watcher then never fires, which is correct.
func (g *pauseGate) PauseCh() <-chan struct{} {
	if g.mgr == nil {
		return nil
	}
	return g.mgr.PauseCh()
}

// ToolInterrupt is the context a shutdown cancels to stop this run's tool
// calls when it has not parked in time (pause.Manager.PauseForShutdown).
func (g *pauseGate) ToolInterrupt() context.Context {
	return g.mgr.ToolInterrupt(g.runID)
}

// Park persists pause_state='paused', blocks until the runtime resumes (or the
// run ctx is cancelled), then restores 'running'. The Manager's BeginPark
// re-checks state under its lock so a run that raced a concurrent resume
// returns immediately without parking.
func (g *pauseGate) Park(ctx context.Context) error {
	resume, shouldPark := g.mgr.BeginPark(g.runID)
	if !shouldPark {
		return nil
	}
	// Parked by the operator's pause: a run whose budget is active time does
	// not spend it here, and the time does not count against its lifetime
	// limit either — the operator stopped the runtime, the run did not linger.
	// What it has spent is recorded before the barrier is credited, so a
	// snapshot taken at the barrier carries it to wherever the run resumes.
	defer providers.BeginPause(ctx)()
	g.recordClock(ctx)
	since := g.openPause(ctx)
	// Persist 'paused' to the store BEFORE marking the run parked in the
	// barrier: Pause() only treats a run as quiesced once MarkParked fires, so
	// this ordering guarantees finalizePause / snapshot (which read the store)
	// see the 'paused' row by the time the barrier releases.
	//
	// If the durable write FAILS we still block (the run stops executing — the
	// quiesce we want) but do NOT MarkParked: the barrier must never count a
	// run as paused when its store row isn't durably 'paused', or
	// paused_runs_count / snapshot would disagree with the store. Pause then
	// reports it as not-yet-parked (a warning), so the operator won't snapshot
	// an inconsistent state.
	if err := g.setPauseState(ctx, store.PauseStatePaused); err != nil {
		slog.Warn("pause: persist paused for run failed — parking without barrier credit", "run_id", g.runID, "err", err)
	} else {
		g.mgr.MarkParked(g.runID)
	}
	defer func() {
		g.mgr.EndPark(g.runID)
		g.endPause(ctx, since)
		// Resume() also flips the rows of the runs this process holds back to
		// running; this per-run flip is idempotent with it. A row no loop
		// holds stays paused for the resume pass.
		_ = g.setPauseState(context.Background(), store.PauseStateRunning)
	}()
	select {
	case <-resume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// recordClock persists the parking run's clock state, when it has a clock,
// under the same bounded non-cancellable ctx as the pause_state write. A failed
// write is logged and the run still parks: it then resumes elsewhere on the
// budget it last recorded, which is the behaviour a run had before any was.
func (g *pauseGate) recordClock(ctx context.Context) {
	clock := providers.RunClockFromContext(ctx)
	if clock == nil || g.saveClock == nil || g.runID == "" {
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pauseStatePersistTimeout)
	defer cancel()
	if err := g.saveClock(wctx, g.runID, clock.State()); err != nil {
		slog.Warn("pause: record the run's clock failed — a resume elsewhere starts from its last recorded budget", "run_id", g.runID, "err", err)
	}
}

// PauseIdle records a run that is WAITING — parked for its next message, or
// held for a review verdict — as paused, without moving it (loop.IdlePauser).
// Same ordering as Park: the store row is durably 'paused' before the barrier
// is credited, and a failed write earns no credit. The run keeps waiting where
// it is; release undoes the record when the runtime resumes or the run moves on.
//
// The clock is handled as Park handles it: the operator's pause stops the
// run's lifetime until release, and what the run has spent is recorded before
// the barrier is credited. A waiting run is exactly what a pause usually finds
// — an orchestrator waiting on its children has no iteration boundary to park
// at — so without this its snapshot carried no clock and it resumed on a
// fresh budget and lifetime.
func (g *pauseGate) PauseIdle(ctx context.Context) (<-chan struct{}, func(), bool) {
	if g.mgr == nil {
		return nil, nil, false
	}
	resume, shouldPark := g.mgr.BeginPark(g.runID)
	if !shouldPark {
		return nil, nil, false
	}
	endPause := providers.BeginPause(ctx)
	g.recordClock(ctx)
	since := g.openPause(ctx)
	if err := g.setPauseState(context.Background(), store.PauseStatePaused); err != nil {
		slog.Warn("pause: persist paused for waiting run failed — no barrier credit", "run_id", g.runID, "err", err)
	} else {
		g.mgr.MarkParked(g.runID)
	}
	var once sync.Once
	return resume, func() {
		once.Do(func() {
			g.mgr.EndPark(g.runID)
			g.endPause(ctx, since)
			_ = g.setPauseState(context.Background(), store.PauseStateRunning)
			endPause()
		})
	}, true
}

// openPause opens a pause on the run's record as it parks — from when the
// runtime paused, the manager's PausedSince, before the barrier is credited so
// a snapshot carries it — and returns that start, which endPause ends as the
// run is released. The manager opens the same pause on every run live when it
// began; the two are one entry.
func (g *pauseGate) openPause(ctx context.Context) time.Time {
	since := g.mgr.PausedSince()
	if since.IsZero() {
		since = time.Now()
	}
	g.writePause(ctx, since, time.Time{})
	return since
}

// endPause ends the pause openPause opened at since, now.
func (g *pauseGate) endPause(ctx context.Context, since time.Time) {
	g.writePause(ctx, since, time.Now())
}

// writePause is recordRunPause under the same bounded, non-cancellable ctx as
// the pause_state write. A failed write is logged and the run parks or goes on
// regardless: a parent that re-arms its timeout_ms after a resume then counts
// that pause, unless the manager's write of it landed.
func (g *pauseGate) writePause(ctx context.Context, since, until time.Time) {
	if g.store == nil || g.runID == "" {
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pauseStatePersistTimeout)
	defer cancel()
	if err := recordRunPause(wctx, g.store, g.runID, since, until); err != nil {
		slog.Warn("pause: record the run's pause failed — a resumed timeout_ms on it counts this pause", "run_id", g.runID, "err", err)
	}
}

// setPauseState writes runs.pause_state under a bounded, non-cancellable ctx so
// the marker survives a run-ctx cancellation racing the pause. Returns the
// store error so Park can decide whether the run earned barrier credit.
func (g *pauseGate) setPauseState(parent context.Context, state string) error {
	if g.store == nil || g.runID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), pauseStatePersistTimeout)
	defer cancel()
	return g.store.SetRunPauseState(ctx, g.runID, state)
}

// newPauseGate builds a PauseGate for runID and registers the run with the
// pause barrier, returning a deregister func to defer at the loop site. Returns
// (nil, no-op) when pause isn't wired (no manager / no store) — the loop then
// skips pausing entirely. The concrete *pauseGate satisfies BOTH loop.PauseGate
// (PauseRequested + Park, used by the loop) and tools.PauseGate (adds PauseCh,
// used by the parallel_spawn park watcher); returning the wider tools.PauseGate
// lets callers both set runOpts.PauseGate and stash it via tools.WithPauseGate.
//
// noTrace is the run's own mode, from whoever is starting it: it is not looked
// up here. A lookup that failed would have to guess, and both guesses are
// wrong — an ordinary run left unparked is missing from the snapshot the
// pause was for, and a no-trace run parked is captured with nothing to
// resume from.
func (s *Server) newPauseGate(runID string, noTrace bool) (tools.PauseGate, func()) {
	if s.pauseMgr == nil || s.store == nil || runID == "" {
		return nil, func() {}
	}
	// A no-trace run is not parked: a parked run is one a snapshot captures
	// and a resume rebuilds from its transcript, and it has none. It runs on
	// through a pause and is reported as unpausable.
	if noTrace {
		s.pauseMgr.RegisterUnpausable(runID)
		return nil, func() { s.pauseMgr.DeregisterUnpausable(runID) }
	}
	s.pauseMgr.RegisterRun(runID)
	return &pauseGate{mgr: s.pauseMgr, store: s.store, runID: runID, saveClock: s.recordRunClock}, func() {
		s.pauseMgr.DeregisterRun(runID)
	}
}

// PauseWatch is the runtime's pause state for a timeout_ms clock
// (teamrun.PauseSignal). It reads the manager at each call, so the Agent and
// TeamDef tools can hold the server before SetPauseManager runs; with no
// manager the runtime is never paused.
func (s *Server) PauseWatch() (bool, <-chan struct{}) {
	return s.pauseMgr.PauseWatch()
}

// runtimePaused reports whether new runs should be rejected (a pause is in
// flight). The admission gate (RFC X / F41) — the help doc already promises
// "new /v1/runs return 503 while pausing/paused".
func (s *Server) runtimePaused() bool {
	return s.pauseMgr != nil && !s.pauseMgr.State().AcceptsNewRuns()
}

// rejectIfPausedHTTP writes a 503 and returns true when the runtime is paused,
// so an HTTP run-admission handler can `if s.rejectIfPausedHTTP(w) { return }`
// BEFORE acquiring a concurrency slot.
func (s *Server) rejectIfPausedHTTP(w http.ResponseWriter) bool {
	if !s.runtimePaused() {
		return false
	}
	writeRuntimePaused(w, runner.ErrRuntimePaused)
	return true
}

// writeRuntimePaused is the HTTP answer to a run start while the runtime is
// paused, err being the admission's refusal: a replica-id clash says so in
// its own words under the same code, since no resume will lift it.
func writeRuntimePaused(w http.ResponseWriter, err error) {
	msg := "runtime is paused (snapshot quiesce); retry after resume"
	if errors.Is(err, runner.ErrReplicaIDClash) {
		msg = err.Error()
	}
	writeJSONError(w, http.StatusServiceUnavailable, "runtime_paused", msg)
}

// SetReplicaIDClash records that another process claimed this replica's
// LOOMCYCLE_REPLICA_ID (coord.ErrReplicaTakenOver): from now on no new run is
// admitted on any surface, and the runs in flight finish. Safe from any
// goroutine; there is no way back short of a restart.
func (s *Server) SetReplicaIDClash() {
	s.replicaIDClash.Store(true)
}

// pausedRunErr returns runner.ErrRuntimePaused when the runtime is paused, for
// the runner.RunOnce admission path (gRPC / webhook / A2A / scheduler). nil
// when not paused.
func (s *Server) pausedRunErr() error {
	// Checked first, and apart from the pause manager's state: an operator
	// resume lifts a pause, not a replica-id clash.
	if s.replicaIDClash.Load() {
		return runner.ErrReplicaIDClash
	}
	if s.runtimePaused() {
		return runner.ErrRuntimePaused
	}
	return nil
}
