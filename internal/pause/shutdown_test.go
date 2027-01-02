package pause

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// parkWhenPaused simulates a run's pause gate: once a pause is declared it
// persists 'paused' and takes barrier credit, as the real gate does, then stays
// parked until resume or stop is closed.
func parkWhenPaused(t *testing.T, m *Manager, s store.Store, runID string, stop <-chan struct{}) <-chan struct{} {
	t.Helper()
	parked := make(chan struct{})
	go func() {
		for m.State() == StateRunning {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
		resume, should := m.BeginPark(runID)
		if !should {
			return
		}
		_ = s.SetRunPauseState(context.Background(), runID, store.PauseStatePaused)
		m.MarkParked(runID)
		close(parked)
		select {
		case <-resume:
		case <-stop:
		}
	}()
	return parked
}

func newShutdownRun(t *testing.T, s store.Store, agentID string) store.Run {
	t.Helper()
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "t", "a", "u")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agentID})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// A shutdown pause parks the runs that reach a boundary, and interrupts the
// tool calls of the runs that do not — only those: a parked run's tools are
// left alone.
func TestManager_ShutdownPauseInterruptsOnlyUnparkedRuns(t *testing.T) {
	m, s, cleanup := newTestManager(t)
	defer cleanup()
	stop := make(chan struct{})
	defer close(stop)

	parker := newShutdownRun(t, s, "parker")
	busy := newShutdownRun(t, s, "busy")
	m.RegisterRun(parker.ID)
	defer m.DeregisterRun(parker.ID)
	m.RegisterRun(busy.ID)
	defer m.DeregisterRun(busy.ID)
	parked := parkWhenPaused(t, m, s, parker.ID, stop)

	start := time.Now()
	res := m.PauseForShutdown(400 * time.Millisecond)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("PauseForShutdown took %s with a 400ms bound", took)
	}
	select {
	case <-parked:
	default:
		t.Fatal("the parking run never parked")
	}
	if err := m.ToolInterrupt(parker.ID).Err(); err != nil {
		t.Errorf("the parked run's tools were interrupted: %v", err)
	}
	if err := m.ToolInterrupt(busy.ID).Err(); err == nil {
		t.Error("the run still working at the interrupt point kept its tools running")
	}
	if res.ParkedRuns != 1 || !slices.Equal(res.InterruptedRuns, []string{busy.ID}) || !slices.Equal(res.UnparkedRuns, []string{busy.ID}) {
		t.Errorf("result = %+v, want 1 parked and %s interrupted and unparked", res, busy.ID)
	}
	if m.State() != StatePaused {
		t.Errorf("state after the shutdown pause = %s, want paused", m.State())
	}
}

// A run interrupted at the interrupt point that then parks — its interrupted
// tool returned and it reached its boundary — is counted parked: the shutdown
// waits for it within the bound.
func TestManager_ShutdownPauseWaitsForInterruptedRunToPark(t *testing.T) {
	m, s, cleanup := newTestManager(t)
	defer cleanup()
	stop := make(chan struct{})
	defer close(stop)

	run := newShutdownRun(t, s, "tool")
	m.RegisterRun(run.ID)
	defer m.DeregisterRun(run.ID)
	// The run is inside a tool call: it reaches its boundary only once the
	// call is interrupted.
	go func() {
		select {
		case <-m.ToolInterrupt(run.ID).Done():
		case <-stop:
			return
		}
		resume, should := m.BeginPark(run.ID)
		if !should {
			return
		}
		_ = s.SetRunPauseState(context.Background(), run.ID, store.PauseStatePaused)
		m.MarkParked(run.ID)
		select {
		case <-resume:
		case <-stop:
		}
	}()

	res := m.PauseForShutdown(800 * time.Millisecond)
	if res.ParkedRuns != 1 || len(res.UnparkedRuns) != 0 || !slices.Equal(res.InterruptedRuns, []string{run.ID}) {
		t.Fatalf("result = %+v, want the interrupted run parked", res)
	}
	got, err := s.GetRun(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PauseState != store.PauseStatePaused {
		t.Errorf("pause_state = %q, want paused", got.PauseState)
	}
}

// A shutdown pause is this replica's alone: nothing is published to the
// others, a cluster resume arriving meanwhile does not wake its runs, and an
// operator's resume is refused.
func TestManager_ShutdownPauseIsLocal(t *testing.T) {
	m, s, cleanup := newTestManager(t)
	defer cleanup()
	row, bp := newFakeRow(), &fakeBus{}
	m.SetRuntimeStateStore(row, time.Nanosecond)
	m.SetBackplane(bp)

	run := newShutdownRun(t, s, "r")
	m.RegisterRun(run.ID)
	defer m.DeregisterRun(run.ID)
	stop := make(chan struct{})
	defer close(stop)
	parkWhenPaused(t, m, s, run.ID, stop)

	_ = m.PauseForShutdown(300 * time.Millisecond)
	if n := bp.published.Load(); n != 0 {
		t.Errorf("a shutdown pause published %d backplane event(s); want none", n)
	}
	if got := row.current(); got != "running" {
		t.Errorf("a shutdown pause wrote %s to the cluster's row", got)
	}
	resume, should := m.BeginPark("late")
	if !should {
		t.Fatal("BeginPark after a shutdown pause says the runtime is running")
	}

	row.set("running")
	if err := m.refresh(true); err != nil {
		t.Fatal(err)
	}
	if m.State() == StateRunning {
		t.Error("a cluster resume un-paused a replica that is shutting down")
	}
	select {
	case <-resume:
		t.Error("a cluster resume woke a run parked for the shutdown")
	default:
	}

	if _, err := m.Resume(context.Background()); !errors.Is(err, ErrNotPaused) {
		t.Errorf("Resume during shutdown = %v, want ErrNotPaused", err)
	}
	if m.State() == StateRunning {
		t.Error("an operator resume un-paused a replica that is shutting down")
	}
}

// A run registering after the interrupt point (none should start, but a
// sub-run of an interrupted parent can) has its tools interrupted from the
// start.
func TestManager_RunRegisteredAfterShutdownInterruptStartsInterrupted(t *testing.T) {
	m, s, cleanup := newTestManager(t)
	defer cleanup()
	run := newShutdownRun(t, s, "busy")
	m.RegisterRun(run.ID)
	defer m.DeregisterRun(run.ID)
	_ = m.PauseForShutdown(100 * time.Millisecond)

	m.RegisterRun("late")
	defer m.DeregisterRun("late")
	if m.ToolInterrupt("late").Err() == nil {
		t.Error("a run registered after the interrupt point can still run tools")
	}
}

func TestManager_ToolInterruptUnregisteredIsNil(t *testing.T) {
	m, _, cleanup := newTestManager(t)
	defer cleanup()
	if m.ToolInterrupt("nope") != nil {
		t.Error("ToolInterrupt of an unregistered run is not nil")
	}
	var nilM *Manager
	if nilM.ToolInterrupt("x") != nil {
		t.Error("ToolInterrupt on a nil manager is not nil")
	}
}

// replicaStampedStore reports each paused row with the replica stamped on it
// in owners: the sqlite store has no replica column (cluster mode requires
// Postgres), so the test supplies what the Postgres store reads.
type replicaStampedStore struct {
	store.Store
	owners map[string]string // run id -> replica id
}

func (s replicaStampedStore) ListPausedRuns(ctx context.Context) ([]store.Run, error) {
	runs, err := s.Store.ListPausedRuns(ctx)
	for i := range runs {
		runs[i].ReplicaID = s.owners[runs[i].ID]
	}
	return runs, err
}

// An operator's resume, in a cluster, wakes only the runs this process holds.
// Any other paused row is left for the resume pass: one another replica
// parked at its shutdown has no loop anywhere, and flipped to running it
// would never be resumed — and one stamped with this replica's id but not
// held here (restored from a snapshot, or left by this replica's previous
// process) is no different.
func TestManager_ResumeFlipsOnlyThisReplicasPausedRows(t *testing.T) {
	base, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	ctx := context.Background()
	sess, _ := base.CreateSession(ctx, "t", "a", "u")
	own, _ := base.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "own"})
	held, _ := base.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "held"})
	other, _ := base.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "other"})
	for _, r := range []store.Run{own, held, other} {
		_ = base.SetRunPauseState(ctx, r.ID, store.PauseStatePaused)
	}
	s := replicaStampedStore{Store: base, owners: map[string]string{
		own.ID: "replica-a", held.ID: "replica-b", other.ID: "replica-b",
	}}
	// own carries this replica's id but no loop here holds it.
	m := NewManager(s, 100*time.Millisecond)
	// held's loop lives here: a run resumed onto this replica, its row not
	// yet re-stamped.
	m.RegisterRun(held.ID)
	defer m.DeregisterRun(held.ID)
	_, _ = m.Pause(ctx, 50*time.Millisecond)

	res, err := m.Resume(ctx)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res.ResumedRunsCount != 1 {
		t.Errorf("ResumedRunsCount = %d, want 1", res.ResumedRunsCount)
	}
	for id, want := range map[string]string{"own": store.PauseStatePaused, "held": store.PauseStateRunning, "other": store.PauseStatePaused} {
		got, _ := base.GetRunByAgentID(ctx, id)
		if got.PauseState != want {
			t.Errorf("%s.PauseState = %q, want %q", id, got.PauseState, want)
		}
	}
}

// At the interrupt point the turn canceller is asked to stop the current turn
// of each run not yet parked — and of none that has parked.
func TestManager_ShutdownPauseCancelsTheTurnOfUnparkedRunsOnly(t *testing.T) {
	m, s, cleanup := newTestManager(t)
	defer cleanup()
	stop := make(chan struct{})
	defer close(stop)
	parker := newShutdownRun(t, s, "parker")
	busy := newShutdownRun(t, s, "busy")
	m.RegisterRun(parker.ID)
	defer m.DeregisterRun(parker.ID)
	m.RegisterRun(busy.ID)
	defer m.DeregisterRun(busy.ID)
	parkWhenPaused(t, m, s, parker.ID, stop)
	var mu sync.Mutex
	var asked []string
	m.SetShutdownTurnCanceller(func(runID string) {
		mu.Lock()
		asked = append(asked, runID)
		mu.Unlock()
	})

	_ = m.PauseForShutdown(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(asked, []string{busy.ID}) {
		t.Errorf("turn cancels = %v, want only the unparked run %s", asked, busy.ID)
	}
}

// In single-replica mode, as in a cluster, Resume flips only the paused rows
// this process holds; an unheld row stays paused.
func TestManager_ResumeInSingleReplicaModeFlipsOnlyHeldRows(t *testing.T) {
	m, s, cleanup := newTestManager(t)
	defer cleanup()
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	r1, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "r1"})
	r2, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "r2"})
	_ = s.SetRunPauseState(ctx, r1.ID, store.PauseStatePaused)
	_ = s.SetRunPauseState(ctx, r2.ID, store.PauseStatePaused)
	m.RegisterRun(r1.ID)
	defer m.DeregisterRun(r1.ID)
	_, _ = m.Pause(ctx, 50*time.Millisecond)
	res, err := m.Resume(ctx)
	if err != nil || res.ResumedRunsCount != 1 {
		t.Fatalf("Resume = %+v, %v; want 1 resumed", res, err)
	}
	for id, want := range map[string]string{"r1": store.PauseStateRunning, "r2": store.PauseStatePaused} {
		got, _ := s.GetRunByAgentID(ctx, id)
		if got.PauseState != want {
			t.Errorf("%s.PauseState = %q, want %q", id, got.PauseState, want)
		}
	}
}

// On a single replica a runtime resume leaves a paused row no loop here holds
// paused, as a cluster replica does: flipped to running it would look live with
// nothing running it, and the resume pass (which lists only paused rows) would
// never pick it up. The held row's loop is woken and its row flipped.
func TestManager_ResumeInSingleReplicaModeLeavesUnheldRowsPaused(t *testing.T) {
	m, s, cleanup := newTestManager(t)
	defer cleanup()
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "a", "u")
	orphan, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "orphan"})
	held, _ := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "held"})
	for _, r := range []store.Run{orphan, held} {
		_ = s.SetRunPauseState(ctx, r.ID, store.PauseStatePaused)
	}
	m.RegisterRun(held.ID)
	defer m.DeregisterRun(held.ID)
	_, _ = m.Pause(ctx, 50*time.Millisecond)

	res, err := m.Resume(ctx)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res.ResumedRunsCount != 1 {
		t.Errorf("ResumedRunsCount = %d, want 1 (only the held run)", res.ResumedRunsCount)
	}
	for id, want := range map[string]string{"orphan": store.PauseStatePaused, "held": store.PauseStateRunning} {
		got, _ := s.GetRunByAgentID(ctx, id)
		if got.PauseState != want {
			t.Errorf("%s.PauseState = %q, want %q", id, got.PauseState, want)
		}
	}
}

// holdFirstResumeFlip blocks Resume's first per-row flip until every woken
// gate has ended (deregistered), so a held/unheld decision made after the wake
// would find the remaining rows unheld.
type holdFirstResumeFlip struct {
	store.Store
	once  sync.Once
	ended []chan struct{}
}

func (h *holdFirstResumeFlip) SetRunPauseState(ctx context.Context, runID, state string) error {
	h.once.Do(func() {
		for _, c := range h.ended {
			select {
			case <-c:
			case <-time.After(5 * time.Second):
			}
		}
	})
	return h.Store.SetRunPauseState(ctx, runID, state)
}

// Resume counts every run it woke, even one whose loop finishes and leaves
// before Resume reaches its row: which rows are held is decided before any
// gate is woken, alongside the paused-list snapshot.
func TestManager_ResumeCountsAWokenRunThatEndsBeforeItsRowIsReached(t *testing.T) {
	base, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	ctx := context.Background()
	sess, _ := base.CreateSession(ctx, "t", "a", "u")
	h := &holdFirstResumeFlip{Store: base}
	m := NewManager(h, 100*time.Millisecond)
	var parked []<-chan struct{}
	for _, id := range []string{"a", "b"} {
		run, _ := base.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: id})
		m.RegisterRun(run.ID)
		ended := make(chan struct{})
		h.ended = append(h.ended, ended)
		p := make(chan struct{})
		parked = append(parked, p)
		go func(runID string) {
			for m.State() == StateRunning {
				time.Sleep(2 * time.Millisecond)
			}
			resume, should := m.BeginPark(runID)
			if !should {
				close(ended)
				return
			}
			_ = base.SetRunPauseState(ctx, runID, store.PauseStatePaused)
			m.MarkParked(runID)
			close(p)
			<-resume
			// The loop wakes, flips its own row and ends at once.
			_ = base.SetRunPauseState(ctx, runID, store.PauseStateRunning)
			m.DeregisterRun(runID)
			close(ended)
		}(run.ID)
	}
	if _, err := m.Pause(ctx, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	for _, p := range parked {
		<-p
	}
	res, err := m.Resume(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.ResumedRunsCount != 2 {
		t.Errorf("ResumedRunsCount = %d, want 2 (both runs were parked here when the resume began)", res.ResumedRunsCount)
	}
}
