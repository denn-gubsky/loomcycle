package pause

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// DefaultPauseTimeout is how long Pause waits for in-flight runs to park
// when the operator omits timeout_ms from POST /v1/runtime/pause. A run
// parks at its next iteration boundary, after the model call or tool calls
// it is in finish; 30 s covers the common case and keeps the operator's
// pause-then-snapshot cycle completing inside a minute.
const DefaultPauseTimeout = 30 * time.Second

// MaxPauseTimeout caps what an operator can request. Without an upper
// bound, an operator typo (300000 vs 30000) leaves the runtime in
// StatePausing for 5 minutes, during which new runs all see 503. The
// 5-minute ceiling is generous — most turns complete in under 30 s.
const MaxPauseTimeout = 5 * time.Minute

// ErrAlreadyPausing is returned when Pause is called while the manager
// is already in StatePausing or StatePaused. Idempotent for the caller
// (the operator can retry POST /v1/runtime/pause without worrying
// about state) but the second call returns this distinguished error so
// HTTP handlers can return 409 rather than 200.
var ErrAlreadyPausing = errors.New("pause: runtime is already pausing or paused")

// ErrNotPaused is returned when Resume is called while the manager is
// in StateRunning. Symmetric with ErrAlreadyPausing.
var ErrNotPaused = errors.New("pause: runtime is not paused")

// PauseResult is the payload POST /v1/runtime/pause returns. The
// duration the wind-down took is the operator-visible quality signal: a
// long one means runs were inside long model or tool calls; Warnings names
// any run that did not park in time.
//
// ForceCancelledCount is always 0: pause never cancels a tool call — a call
// in flight runs to completion and its run parks at the next boundary. The
// field stays because it is on every transport's pause result (HTTP, gRPC,
// MCP, the TS and Python clients); removing it is a wire change of its own.
type PauseResult struct {
	State               string `json:"state"`
	DurationMs          int64  `json:"duration_ms"`
	ForceCancelledCount int    `json:"force_cancelled_count"`
	PausedRunsCount     int    `json:"paused_runs_count"`
	// UnpausableRunsCount is the runs on this replica that a pause does not
	// park: no-trace runs, which have nothing stored to resume from. They
	// keep running through the pause, a snapshot leaves them out, and if the
	// process stops they are lost. Absent when there are none.
	UnpausableRunsCount int      `json:"unpausable_runs_count,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`
}

// ResumeResult is the payload POST /v1/runtime/resume returns. After
// resume, the manager re-marks each previously-paused run as running
// in the store; the actual loop re-entry happens when the runner's
// goroutine for that run picks up the broadcast.
type ResumeResult struct {
	State            string   `json:"state"`
	ResumedRunsCount int      `json:"resumed_runs_count"`
	Warnings         []string `json:"warnings,omitempty"`
}

// StateSnapshot is the payload GET /v1/runtime/state returns. Cheap to
// compute — atomic load on the state, single SELECT for paused runs.
type StateSnapshot struct {
	State           string `json:"state"`
	PausedRunsCount int    `json:"paused_runs_count"`
}

// Manager is the single per-server pause/resume coordinator. Owns the
// process-local atomic state, the broadcast channel the loop watches
// at iteration boundaries, and the in-flight-run registry the pause
// barrier waits on.
//
// Concurrency: state load + PauseCh read are lock-free (atomic + chan
// receive). Pause / Resume serialise on `mu` to keep transitions
// linear. The in-flight run registry uses a sync.Map so per-run
// registration doesn't contend with state transitions.
type Manager struct {
	state atomic.Int32

	// mu serialises Pause/Resume so the state transition + DB
	// checkpoint + broadcast-channel swap are a single critical
	// section.
	mu sync.Mutex

	// pauseCh is closed when pause is declared, signalling the
	// boundary check in loop.Run. On resume, a fresh channel is
	// allocated so the next pause has a clean signal.
	pauseCh chan struct{}

	// pausedAt is when the current pause began (Pause, or a cluster pause
	// applied here); zero while running. Guarded by mu.
	pausedAt time.Time

	// recorder writes the pause onto each run live here when it begins and
	// ends (SetRunPauseRecorder); nil records nothing. recorded are the runs
	// it was opened on for the current pause, ended at the resume. Both
	// guarded by mu.
	recorder RunPauseRecorder
	recorded []string

	// resumeCh is closed on Resume to WAKE runs parked at an iteration
	// boundary (the loop's PauseGate.Park selects on it). A fresh one is
	// allocated each Resume so the next pause cycle has a clean signal.
	// Mirror of pauseCh — pauseCh signals "stop", resumeCh signals "go".
	resumeCh chan struct{}

	// activeRuns is the in-flight-run registry the PauseGate registers
	// with (RegisterRun on loop entry, DeregisterRun on exit, parked flag
	// set while a run is parked at a boundary). Pause()'s Stage-2 barrier
	// waits until every registered run is parked (or the deadline) so
	// paused_runs_count is meaningful on return. Key: runID; value:
	// *runEntry. sync.Map so per-run registration doesn't contend with
	// state transitions.
	activeRuns sync.Map

	// shutdown is set once a shutdown pause begins (PauseForShutdown) and never
	// cleared: the process is exiting. While set, the pause is this replica's
	// alone — State() reads only the in-process state, and neither a cluster
	// resume nor an operator's resume lifts it.
	shutdown atomic.Bool

	// turnCanceller stops a run's current turn (SetShutdownTurnCanceller); nil
	// stops none. Guarded by mu.
	turnCanceller func(runID string)

	// toolsInterrupted is set at a shutdown pause's interrupt point. A run
	// registering after it starts with its tool calls interrupted.
	toolsInterrupted atomic.Bool

	// unpausable is the runs that take no part in a pause (RegisterUnpausable).
	// Not in activeRuns, so the barrier never waits for them.
	unpausable sync.Map

	// store is used to persist runs.pause_state and to list paused
	// runs on resume. Manager treats the store as the source of
	// truth — process-local atomic is the fast path; DB is the
	// recovery / multi-replica-future path.
	store store.Store

	// defaultTimeout is how long Pause waits for runs to park when the
	// operator supplies no timeout_ms.
	defaultTimeout time.Duration

	// v0.12.3 Phase 4 — cluster-mode wiring. All nil in single-replica
	// mode (LOOMCYCLE_REPLICA_ID unset); the manager runs exactly as
	// v0.11.x with no DB-state reads, no backplane publishes.

	// row is the cluster's pause-state row. It is the truth: a backplane
	// message only says to read it, and a replica that missed one reads it on
	// a timer. Set once at boot; atomic so State() reads it lock-free.
	row atomic.Pointer[clusterRow]

	// bp tells the other replicas to read the row. Guarded by mu.
	bp coord.Backplane

	// refreshMu lets one read of the row run at a time, so a slow read can
	// never land after a newer one. Taken before mu, never under it.
	refreshMu sync.Mutex
	// checkedAt is when the row was last asked for (unix nanos), whatever
	// came of it; State() asks again once cacheTTL (nanos) has passed.
	checkedAt atomic.Int64
	cacheTTL  atomic.Int64
	// pollEvery is how often a clustered replica reads the row unasked.
	pollEvery time.Duration

	// rowAt identifies the row version this replica last applied or wrote
	// (its state_changed_at). changing is set while this replica writes the
	// row, and writes counts those writes: a read that overlaps one is
	// dropped, or it would put back the state from before it. pausingHere is
	// set while Pause runs on this replica. All guarded by mu.
	rowAt       time.Time
	changing    bool
	writes      uint64
	pausingHere bool

	// recordDone closes once the latest pause-record writes are done; the
	// next ones start after it, so a pause is never ended before it was
	// opened. nil before the first. Guarded by mu.
	recordDone <-chan struct{}
}

// RunPauseRecorder writes a runtime pause onto one run's own record: until
// zero opens a pause that began at since; otherwise it ends, at until, the
// pause opened at since. The run's record is where a parent re-arming the
// run's timeout_ms after a restart or a restore reads its pauses from.
type RunPauseRecorder func(ctx context.Context, runID string, since, until time.Time) error

// runPauseRecordTimeout bounds one run's pause-record write, as the pause
// gate bounds its own store writes, so a wedged store cannot hold a pause or a
// resume forever.
const runPauseRecordTimeout = 5 * time.Second

// runEntry tracks one in-flight run for the pause barrier. parked flips
// true while the run's loop is parked at an iteration boundary. interrupt is
// cancelled when a shutdown pause stops the run's tool calls (ToolInterrupt);
// stop releases it when the run deregisters.
type runEntry struct {
	parked    atomic.Bool
	interrupt context.Context
	stop      context.CancelFunc
}

// NewManager constructs a Manager wired to the given store. The
// initial state is StateRunning; no pause is in flight. timeout is the
// default wait for runs to park when POST /v1/runtime/pause omits
// timeout_ms; pass 0 to use DefaultPauseTimeout.
func NewManager(s store.Store, timeout time.Duration) *Manager {
	if timeout <= 0 {
		timeout = DefaultPauseTimeout
	}
	if timeout > MaxPauseTimeout {
		timeout = MaxPauseTimeout
	}
	m := &Manager{
		store:          s,
		pauseCh:        make(chan struct{}),
		resumeCh:       make(chan struct{}),
		defaultTimeout: timeout,
		pollEvery:      defaultPollInterval,
	}
	m.state.Store(int32(StateRunning))
	return m
}

// State returns the current RuntimeState. Lock-free atomic read in
// single-replica mode; in cluster mode the shared row is read at most once per
// cache TTL first, so any replica converges on the cluster-wide state within
// it. Safe to call from any goroutine including the loop's hot path.
func (m *Manager) State() RuntimeState {
	if m == nil {
		return StateRunning
	}
	// A replica shutting down is paused whatever the cluster says: its pause
	// is its own, and the cluster row still reads running for the others.
	if !m.shutdown.Load() {
		if err := m.refresh(false); err != nil {
			slog.Warn("pause: could not read the cluster's pause state (serving in-process state)", "err", err)
		}
	}
	return loadState(&m.state)
}

// PauseCh returns the channel the loop's iteration-boundary check
// selects on. The channel is closed when pause is declared; old
// callers holding the channel see the close. After resume, a new
// channel is allocated; old captures see the OLD channel which
// remains closed (loops that started before resume see the pause
// signal). Always returns a non-nil channel.
//
// The receive operation `<-m.PauseCh()` is the hot-path check; it
// returns immediately (the channel is closed) when pause is declared
// and blocks otherwise. The loop wraps it in a non-blocking select
// (`case <-pauseCh: ... default: ...`) so unrelated runs aren't
// suspended.
func (m *Manager) PauseCh() <-chan struct{} {
	if m == nil {
		return nil // nil channel blocks forever; safe for old callers
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pauseCh
}

// PauseWatch reports whether the runtime is paused — pausing or paused, from
// the moment the operator pauses it — and returns a channel closed at its next
// change: the pause signal while running, the resume signal while paused. A
// timeout_ms clock stops on it (teamrun.PauseSignal). Reads the in-process
// state, which a cluster pause reaches through the backplane. A nil manager is
// never paused and never changes.
func (m *Manager) PauseWatch() (paused bool, changed <-chan struct{}) {
	if m == nil {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if loadState(&m.state) == StateRunning {
		return false, m.pauseCh
	}
	return true, m.resumeCh
}

// PausedSince is when the current pause began — the operator's pause, before
// any run parked for it — or zero while the runtime runs. A run parking for
// the pause records it, so a timeout_ms re-armed after a restore leaves out
// what the live clock left out. A nil manager is never paused.
func (m *Manager) PausedSince() time.Time {
	if m == nil {
		return time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pausedAt
}

// SetRunPauseRecorder installs what records a pause on every run live here.
//
// A run parking for a pause records it itself (its pause gate), but a run
// that is inside a tool or a model call for the whole pause never parks, so
// it recorded nothing — and a parent that re-armed its timeout_ms after a
// restart or a restore counted that pause against it, though the live clock
// had stopped for it. The manager knows every run live when the pause begins
// (the barrier's registry), so it opens the pause on each of them and ends it
// at the resume. The pause gate's own writes name the same pause, so the two
// land as one entry whichever comes first.
func (m *Manager) SetRunPauseRecorder(r RunPauseRecorder) {
	m.mu.Lock()
	m.recorder = r
	m.mu.Unlock()
}

// liveRunIDs lists the runs registered with the barrier.
func (m *Manager) liveRunIDs() []string {
	var ids []string
	m.activeRuns.Range(func(k, _ any) bool {
		ids = append(ids, k.(string))
		return true
	})
	return ids
}

// recordRunPauses opens (until zero) or ends the pause that began at since on
// each run, in the background and once after is closed (nil waits for
// nothing); the returned channel closes once every write is done. A failed write is logged: a parent re-arming that run's timeout_ms
// then counts the pause, as it did before any pause was recorded here.
func recordRunPauses(after <-chan struct{}, rec RunPauseRecorder, ids []string, since, until time.Time) <-chan struct{} {
	done := make(chan struct{})
	if rec == nil || len(ids) == 0 {
		if after != nil {
			return after // nothing to write, but earlier writes may be pending
		}
		close(done)
		return done
	}
	safego.Go(context.Background(), "pause.record_run_pauses", func() {
		defer close(done)
		if after != nil {
			<-after
		}
		for _, id := range ids {
			ctx, cancel := context.WithTimeout(context.Background(), runPauseRecordTimeout)
			if err := rec(ctx, id, since, until); err != nil {
				slog.Warn("pause: record the pause on run failed — a resumed timeout_ms on it counts this pause", "run_id", id, "err", err)
			}
			cancel()
		}
	})
	return done
}

// RegisterRun adds a run to the in-flight registry so Pause()'s barrier knows
// to wait for it to reach an iteration boundary. Called by the run's PauseGate
// (via the server) at loop entry. Idempotent. No-op on a nil manager.
func (m *Manager) RegisterRun(runID string) {
	if m == nil || runID == "" {
		return
	}
	if _, ok := m.activeRuns.Load(runID); ok {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	if _, loaded := m.activeRuns.LoadOrStore(runID, &runEntry{interrupt: ctx, stop: stop}); loaded {
		stop()
		return
	}
	// Stored before the flag is read, so an interrupt racing this either sees
	// the entry or is seen here.
	if m.toolsInterrupted.Load() {
		stop()
	}
}

// RegisterUnpausable records a run that a pause does not park. It is counted
// in the pause report and otherwise left alone.
func (m *Manager) RegisterUnpausable(runID string) {
	if m == nil || runID == "" {
		return
	}
	m.unpausable.Store(runID, struct{}{})
}

// DeregisterUnpausable removes a run recorded by RegisterUnpausable.
func (m *Manager) DeregisterUnpausable(runID string) {
	if m == nil || runID == "" {
		return
	}
	m.unpausable.Delete(runID)
}

// UnpausableRuns is how many unpausable runs are in flight on this replica.
func (m *Manager) UnpausableRuns() int {
	if m == nil {
		return 0
	}
	n := 0
	m.unpausable.Range(func(_, _ any) bool { n++; return true })
	return n
}

// DeregisterRun removes a run from the registry (loop exit — completed,
// failed, or cancelled). A deregistered run no longer holds back the barrier.
func (m *Manager) DeregisterRun(runID string) {
	if m == nil || runID == "" {
		return
	}
	if e, ok := m.activeRuns.LoadAndDelete(runID); ok {
		e.(*runEntry).stop()
	}
}

// ToolInterrupt is the context a run's tool calls are interrupted by: it is
// cancelled when a shutdown pause gives up waiting for the run to park
// (PauseForShutdown). nil when the run is not registered here.
func (m *Manager) ToolInterrupt(runID string) context.Context {
	if m == nil || runID == "" {
		return nil
	}
	if e, ok := m.activeRuns.Load(runID); ok {
		return e.(*runEntry).interrupt
	}
	return nil
}

// HoldsRun reports whether a run's loop is registered with this manager, i.e.
// its goroutine is alive in this process (running or parked). The paused-run
// resume uses it to leave a live parked run alone: its store row says
// 'paused' exactly as restored data does. False on a nil manager.
func (m *Manager) HoldsRun(runID string) bool {
	if m == nil || runID == "" {
		return false
	}
	_, ok := m.activeRuns.Load(runID)
	return ok
}

// BeginPark is called by a run's PauseGate at an iteration boundary when a
// pause is in effect. Under the manager lock it RE-CHECKS state (so a run that
// raced a concurrent Resume does not park) and returns the resume channel to
// wait on. shouldPark=false means the runtime is already running again — the
// caller must not park. It does NOT mark the run parked: the caller must
// persist pause_state='paused' to the store FIRST, then call MarkParked, so
// the Pause() barrier (which waits on the parked flag) never reports a run
// parked before its store row is durably 'paused' (else finalizePause /
// snapshot, which read the store, would miss it).
func (m *Manager) BeginPark(runID string) (resume <-chan struct{}, shouldPark bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if loadState(&m.state) == StateRunning {
		return nil, false
	}
	return m.resumeCh, true
}

// MarkParked flags a run parked for the Pause() barrier. Called by the
// PauseGate AFTER it has persisted pause_state='paused' (see BeginPark).
func (m *Manager) MarkParked(runID string) {
	if m == nil {
		return
	}
	if e, ok := m.activeRuns.Load(runID); ok {
		e.(*runEntry).parked.Store(true)
	}
}

// EndPark clears a run's parked flag (the loop woke and is resuming).
func (m *Manager) EndPark(runID string) {
	if m == nil {
		return
	}
	if e, ok := m.activeRuns.Load(runID); ok {
		e.(*runEntry).parked.Store(false)
	}
}

// runsQuiesced reports whether every registered in-flight run is parked at a
// boundary (or none are registered). total is the registered count; used by
// Pause()'s Stage-2 barrier and for the not-all-parked warning.
func (m *Manager) runsQuiesced() (allParked bool, total, parked int) {
	m.activeRuns.Range(func(_, v any) bool {
		total++
		if v.(*runEntry).parked.Load() {
			parked++
		}
		return true
	})
	return total == parked, total, parked
}

// unparkedRunIDs returns the registered runs that have NOT reached a pause
// boundary yet — used to name them in the timeout/cancel warning. The classic
// case is a fan-out PARENT blocked in Agent.parallel_spawn: its loop is
// suspended in the tool while its children park, so it can't reach its own
// boundary until the spawn returns (on resume). Snapshotting mid-fan-out would
// capture the parked children WITHOUT the parent, so callers must snapshot only
// at a quiescent boundary (a clean Pause with no warning).
func (m *Manager) unparkedRunIDs() []string {
	var out []string
	m.activeRuns.Range(func(k, v any) bool {
		if !v.(*runEntry).parked.Load() {
			out = append(out, k.(string))
		}
		return true
	})
	return out
}

// unparkedWarning builds the "runs didn't reach a boundary" warning (shared by
// the deadline + caller-cancel paths), naming the runs so an operator knows a
// fan-out parent (or a long tool/provider turn) held back the quiesce — and
// that paused_runs_count therefore excludes them. Empty when all parked.
func (m *Manager) unparkedWarning(whenPhrase string) string {
	ids := m.unparkedRunIDs()
	if len(ids) == 0 {
		return ""
	}
	return fmt.Sprintf(
		"%d in-flight run(s) did not reach a pause boundary %s — still executing a tool / "+
			"provider turn (e.g. a fan-out PARENT blocked in parallel_spawn whose children HAVE "+
			"parked); they park on their next boundary, so paused_runs_count excludes them. Snapshot "+
			"only at a quiescent boundary (a clean Pause with no warning), not mid-fan-out. runs: %s",
		len(ids), whenPhrase, strings.Join(ids, ", "))
}

// Pause transitions the manager from StateRunning → StatePausing →
// StatePaused. Closes the pause broadcast channel (each run's loop sees it
// at its next iteration boundary and parks there), then waits for every
// in-flight run to park or for the deadline.
//
// Returns ErrAlreadyPausing when the manager is not in StateRunning.
//
// Nothing in flight is cancelled. A run inside a model call or tool calls
// finishes them, records their results, and parks at the top of its next
// iteration — never between a tool_use and its tool_result. timeout (the
// operator-supplied or DefaultPauseTimeout) bounds only the wait: a run
// still working at the deadline is named in a warning and parks at its
// next boundary regardless.
func (m *Manager) Pause(ctx context.Context, timeout time.Duration) (PauseResult, error) {
	if m == nil {
		return PauseResult{}, errors.New("pause: nil Manager")
	}
	start := time.Now()
	if timeout <= 0 {
		timeout = m.defaultTimeout
	}
	if timeout > MaxPauseTimeout {
		timeout = MaxPauseTimeout
	}

	// In a cluster the row decides: another replica may have paused since this
	// one last looked. If it cannot be read or written, nothing has changed
	// here either — a pause only some replicas know of is what strands runs.
	if err := m.refresh(true); err != nil {
		return PauseResult{State: loadState(&m.state).String()}, fmt.Errorf("pause: read the cluster's pause state: %w", err)
	}
	// Every run live now has its pause opened on its record, whether or not
	// it reaches a boundary to park at. Written alongside the barrier wait and
	// finished before the pause is final, so a snapshot taken once Pause
	// returns carries the entries.
	var recorded <-chan struct{}
	err := m.change(StatePausing, 0, func() error {
		if loadState(&m.state) != StateRunning {
			return ErrAlreadyPausing
		}
		return nil
	}, func() {
		m.pausingHere = true
		m.transitionLocked(StatePausing)
		recorded = m.recordDone
	})
	if err != nil {
		if errors.Is(err, errChangedElsewhere) {
			m.refreshLogged()
			err = fmt.Errorf("%w: %w", ErrAlreadyPausing, err)
		}
		return PauseResult{State: loadState(&m.state).String()}, err
	}
	defer m.donePausing()
	m.announce("pause")

	// Wait for every in-flight run to reach a pause boundary (PauseGate.Park
	// persisting pause_state='paused'), or hit the deadline. Waiting for runs
	// to park is what makes paused_runs_count meaningful on return — a run
	// blocked in a long tool / provider turn parks at its NEXT boundary,
	// bounded by this deadline.
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()

	var warnings []string
	for {
		if runsParked, _, _ := m.runsQuiesced(); runsParked {
			break
		}
		if loadState(&m.state) == StateRunning {
			break // resumed from another replica: these runs will not park
		}
		select {
		case <-ctx.Done():
			// Caller cancelled the pause request; transition to
			// StatePaused and return the partial result.
			if w := m.unparkedWarning("at cancellation"); w != "" {
				warnings = append(warnings, w)
			}
			return m.finalizePause(start, recorded, append(warnings,
				fmt.Sprintf("pause request cancelled by caller: %v", ctx.Err()))), nil
		case <-deadline.C:
			if w := m.unparkedWarning("within the timeout"); w != "" {
				warnings = append(warnings, w)
			}
			break
		case <-tick.C:
			continue
		}
		// deadline path falls through; break above only breaks the
		// select, so we explicitly exit the for-loop here.
		break
	}

	return m.finalizePause(start, recorded, warnings), nil
}

// donePausing marks this replica's Pause as over.
func (m *Manager) donePausing() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pausingHere = false
}

// finalizePause waits for the live runs' pause records, queries the count of
// runs that committed pause_state='paused' to the DB, transitions to
// StatePaused (the cluster's row first, with that count), and assembles the
// PauseResult payload.
func (m *Manager) finalizePause(start time.Time, recorded <-chan struct{}, warnings []string) PauseResult {
	if recorded != nil {
		<-recorded
	}
	paused, err := m.store.ListPausedRuns(context.Background())
	pausedCount := 0
	if err != nil {
		slog.Warn("pause: ListPausedRuns failed during finalize", "err", err)
		warnings = append(warnings, "could not enumerate paused runs (state still transitioned to paused)")
	} else {
		pausedCount = len(paused)
	}

	err = m.change(StatePaused, pausedCount, func() error {
		if loadState(&m.state) == StateRunning {
			return errChangedElsewhere
		}
		return nil
	}, func() { m.transitionLocked(StatePaused) })
	switch {
	case errors.Is(err, errChangedElsewhere):
		m.refreshLogged()
	case err != nil:
		// The cluster already reads "pausing", which holds every replica as
		// "paused" does and can be resumed from any of them.
		slog.Warn("pause: could not record the finished pause for the cluster", "err", err)
		warnings = append(warnings, fmt.Sprintf("could not record the finished pause for the cluster, which reads pausing: %v", err))
		m.pausedHere()
	}
	state := loadState(&m.state)
	if state == StateRunning {
		warnings = append(warnings, "the pause was lifted from another replica before it finished; the runtime is running")
	}

	return PauseResult{
		State:           state.String(),
		DurationMs:      time.Since(start).Milliseconds(),
		PausedRunsCount: pausedCount,
		// Counted at the end: one that finished while the others parked is
		// no longer something a snapshot would miss.
		UnpausableRunsCount: m.UnpausableRuns(),
		Warnings:            warnings,
	}
}

// pausedHere takes a pause that has begun to paused on this replica alone.
func (m *Manager) pausedHere() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if loadState(&m.state) != StateRunning {
		m.transitionLocked(StatePaused)
	}
}

// resumableLocked reports whether a resume may go ahead. A pausing runtime can
// be resumed from any replica but the one whose Pause is still waiting: were it
// not, a replica that died mid-pause would leave the cluster paused for good.
// Caller holds mu.
func (m *Manager) resumableLocked() error {
	if m.shutdown.Load() {
		return fmt.Errorf("%w: the runtime is shutting down", ErrNotPaused)
	}
	if loadState(&m.state) == StateRunning || m.pausingHere {
		return ErrNotPaused
	}
	return nil
}

func (m *Manager) resumable() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resumableLocked()
}

// Resume transitions StatePaused → StateRunning. Allocates a fresh
// pauseCh so the next Pause has a clean signal; flips each
// pause_state='paused' row whose loop this process holds back to
// 'running' in the store (rows nothing here holds stay paused). Returns
// ErrNotPaused when the manager is in StateRunning, or its own Pause is still
// waiting for runs to park. In a cluster the shared row is written first; when
// it cannot be, nothing changes and the error is returned.
//
// Resume is intentionally CHEAP: the actual loop re-entry happens
// when each run's goroutine wakes up and observes the new state. The
// resume call's job is only to clear the brakes; it doesn't drive
// the runs forward.
func (m *Manager) Resume(ctx context.Context) (ResumeResult, error) {
	if m == nil {
		return ResumeResult{}, errors.New("resume: nil Manager")
	}
	notResumed := func(err error) (ResumeResult, error) {
		return ResumeResult{State: loadState(&m.state).String()}, err
	}
	// Refused whatever the row says, so before reading it.
	if m.shutdown.Load() {
		return notResumed(m.resumable())
	}
	if err := m.refresh(true); err != nil {
		return notResumed(fmt.Errorf("resume: read the cluster's pause state: %w", err))
	}
	if err := m.resumable(); err != nil {
		return notResumed(err)
	}

	// Snapshot the paused set BEFORE waking any gate. While the manager is
	// still StatePaused the gates are parked (selecting on resumeCh) and no new
	// runs are admitted, so this list is a stable, accurate count. If we woke
	// the gates first (the old ordering: close(resumeCh) then ListPausedRuns),
	// a woken gate flips its own pause_state back to running and races the
	// list — under-counting ResumedRunsCount nondeterministically (the flaky
	// TestManager_PauseWaitsForRunToPark). The per-run SetRunPauseState(running)
	// below is idempotent with a gate's self-flip; only the count must be
	// snapshotted pre-wake.
	paused, listErr := m.store.ListPausedRuns(ctx)

	// Checked again under the lock: a concurrent Resume, or a shutdown pause,
	// may have come between. The loser reports ErrNotPaused.
	held := make(map[string]bool, len(paused))
	var ended <-chan struct{}
	var late error
	err := m.change(StateRunning, 0, m.resumableLocked, func() {
		// A shutdown that began while the row was written keeps its own runs
		// parked; the rest of the cluster has resumed.
		if late = m.resumableLocked(); late != nil {
			return
		}
		// Decide which listed rows a loop here holds while every gate is still
		// parked: once woken, a run can finish and deregister before the loop
		// below reaches its row, and deciding then would under-count it.
		for _, r := range paused {
			held[r.ID] = m.HoldsRun(r.ID)
		}
		m.transitionLocked(StateRunning)
		ended = m.recordDone
	})
	if errors.Is(err, errChangedElsewhere) {
		m.refreshLogged()
		err = fmt.Errorf("%w: %w", ErrNotPaused, err)
	}
	if err != nil {
		return notResumed(err)
	}
	m.announce("resume")
	if late != nil {
		return notResumed(late)
	}
	// End the pause opened on every run live at the pause before answering:
	// an entry left open reads as a pause still going, which never lets a
	// re-armed timeout_ms run out.
	defer func() {
		if ended != nil {
			<-ended
		}
	}()

	// The gates are now woken (above); even if the snapshot failed we must not
	// short-circuit before that. Handle the snapshot error here for the count.
	if listErr != nil {
		slog.Warn("resume: ListPausedRuns failed", "err", listErr)
		return ResumeResult{
			State:    StateRunning.String(),
			Warnings: []string{fmt.Sprintf("could not enumerate paused runs: %v", listErr)},
		}, nil
	}
	resumed := 0
	var warnings []string
	for _, r := range paused {
		// Only the runs this process holds. ListPausedRuns is cluster-wide:
		// another live replica's parked runs are flipped by their own gates
		// as the resume reaches it, and any row no loop here holds — a
		// stopped replica's, a restored one, one a failed or refused resume
		// left paused, even one stamped with this replica's id by an earlier
		// process — has no loop to wake: flipped to running it would look
		// live with nothing running it, and the resume pass, which lists only
		// paused rows, would never take it. It stays paused for that pass.
		// This holds on a single replica too.
		if !held[r.ID] {
			continue
		}
		if err := m.store.SetRunPauseState(ctx, r.ID, store.PauseStateRunning); err != nil {
			warnings = append(warnings, fmt.Sprintf("set %s pause_state=running: %v", r.ID, err))
			continue
		}
		resumed++
	}
	return ResumeResult{
		State:            StateRunning.String(),
		ResumedRunsCount: resumed,
		Warnings:         warnings,
	}, nil
}

// Snapshot returns the current state + paused run count for the
// GET /v1/runtime/state handler. Cheap: one atomic load + one COUNT
// query (the store's ListPausedRuns is bounded by the partial index).
func (m *Manager) Snapshot(ctx context.Context) (StateSnapshot, error) {
	if m == nil {
		return StateSnapshot{State: StateRunning.String()}, nil
	}
	state := m.State()
	if state == StateRunning {
		// Fast path: no need to query when we know no runs are paused.
		// (Edge case: a run in StatePaused while manager is StateRunning
		// is impossible — paused runs only exist after Pause completes,
		// and Resume flips them all back. Still, query for safety.)
		paused, _ := m.store.ListPausedRuns(ctx)
		return StateSnapshot{State: state.String(), PausedRunsCount: len(paused)}, nil
	}
	paused, err := m.store.ListPausedRuns(ctx)
	if err != nil {
		return StateSnapshot{State: state.String()}, err
	}
	return StateSnapshot{State: state.String(), PausedRunsCount: len(paused)}, nil
}

// SetShutdownTurnCanceller installs what stops a run's current turn at a
// shutdown pause's interrupt point. A run whose turn can be stopped (an
// interactive or a resident run) then parks waiting for its next message — a
// clean boundary — even when it is inside a model call, where interrupting its
// tools alone would leave it unparked. fn is told the run id and stops nothing
// for a run with no stoppable turn.
func (m *Manager) SetShutdownTurnCanceller(fn func(runID string)) {
	m.mu.Lock()
	m.turnCanceller = fn
	m.mu.Unlock()
}
