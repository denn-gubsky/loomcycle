package pause

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/coord"
)

// fakeRow is the cluster's pause-state row, shared by the replicas of a test.
type fakeRow struct {
	mu      sync.Mutex
	state   string
	at      time.Time
	getErr  error
	swapErr error
	// onGet runs after the row is read and before the read returns; onSwap
	// before the row is written.
	onGet, onSwap func()
}

func newFakeRow() *fakeRow { return &fakeRow{state: "running", at: time.Unix(1000, 0)} }

func (r *fakeRow) Get(context.Context) (string, time.Time, error) {
	r.mu.Lock()
	state, at, err, hook := r.state, r.at, r.getErr, r.onGet
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return state, at, nil
}

func (r *fakeRow) Swap(_ context.Context, seen time.Time, state string, _ int) (time.Time, bool, error) {
	r.mu.Lock()
	hook := r.onSwap
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.swapErr != nil {
		return time.Time{}, false, r.swapErr
	}
	if !seen.Equal(r.at) {
		return time.Time{}, false, nil
	}
	r.write(state)
	return r.at, true, nil
}

// write stores a state as a new version. Caller holds mu.
func (r *fakeRow) write(state string) {
	r.state, r.at = state, r.at.Add(time.Microsecond)
}

// set writes the row as a replica outside the test would.
func (r *fakeRow) set(state string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.write(state)
}

func (r *fakeRow) with(f func(*fakeRow)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r)
}

func (r *fakeRow) current() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// fakeBus delivers a message to every subscriber, or to none while down is
// set, as the Postgres backplane does while its LISTEN connection is.
type fakeBus struct {
	mu        sync.Mutex
	subs      []chan coord.Event
	down      atomic.Bool
	published atomic.Int32
}

func (b *fakeBus) Publish(_ context.Context, topic string, payload []byte) error {
	b.published.Add(1)
	if b.down.Load() {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ch := range b.subs {
		select {
		case ch <- coord.Event{Topic: topic, Payload: payload}:
		default: // a full subscriber loses the message
		}
	}
	return nil
}

func (b *fakeBus) Subscribe(context.Context, string) (<-chan coord.Event, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan coord.Event, 16)
	b.subs = append(b.subs, ch)
	return ch, nil
}

func (b *fakeBus) Close() error { return nil }

// onRow puts a new manager on the row. It reads it only when asked to: there
// is no bus and no poll.
func onRow(t *testing.T, row clusterRow) *Manager {
	t.Helper()
	m, _, cleanup := newTestManager(t)
	t.Cleanup(cleanup)
	m.SetRuntimeStateStore(row, time.Nanosecond)
	return m
}

// replica is onRow with the bus and the poll running.
func replica(t *testing.T, row clusterRow, bus *fakeBus, poll time.Duration) *Manager {
	t.Helper()
	m := onRow(t, row)
	m.pollEvery = poll
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	m.SetBackplane(bus)
	if err := m.SubscribeBackplane(ctx, bus); err != nil {
		t.Fatal(err)
	}
	return m
}

const never = time.Hour

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal(what)
	}
}

func mustPause(t *testing.T, m *Manager) {
	t.Helper()
	res, err := m.Pause(context.Background(), 50*time.Millisecond)
	if err != nil || res.State != "paused" {
		t.Fatalf("Pause = %+v, %v; want paused", res, err)
	}
}

func mustResume(t *testing.T, m *Manager) {
	t.Helper()
	if res, err := m.Resume(context.Background()); err != nil || res.State != "running" {
		t.Fatalf("Resume = %+v, %v; want running", res, err)
	}
}

// park parks a run on m and returns what wakes it.
func park(t *testing.T, m *Manager, runID string) <-chan struct{} {
	t.Helper()
	resume, should := m.BeginPark(runID)
	if !should {
		t.Fatal("BeginPark on a paused replica says it is running")
	}
	return resume
}

func TestCluster_PauseAndResumeReachTheOtherReplica(t *testing.T) {
	row, bus := newFakeRow(), &fakeBus{}
	a, b := replica(t, row, bus, never), replica(t, row, bus, never)

	// Nobody asks b for its state: its runs watch the channels.
	stop := b.PauseCh()
	mustPause(t, a)
	waitClosed(t, stop, "the pause never reached the other replica's runs")
	wake := park(t, b, "r")
	mustResume(t, a)
	waitClosed(t, wake, "the resume never reached the other replica's parked run")
	if isClosed(b.PauseCh()) {
		t.Error("the running replica's pause signal is still raised")
	}
}

// A replica may read the row between the write and the message about it. The
// read must do all that the message would have: it used to change the state
// alone, and the message that followed found nothing left to do, so a parked
// run slept for good and a running one never stopped.
func TestCluster_AReadBeforeTheMessageMovesTheRunsToo(t *testing.T) {
	row := newFakeRow()
	a, b := onRow(t, row), onRow(t, row)

	stop := b.PauseCh()
	mustPause(t, a)
	if b.State() != StatePaused || !isClosed(stop) {
		t.Fatalf("after reading the row: state %s, runs told to stop %v; want paused, true", b.State(), isClosed(stop))
	}
	b.onBackplaneEvent(busEvent("pause")) // late, and a no-op

	wake := park(t, b, "r")
	mustResume(t, a)
	if b.State() != StateRunning || !isClosed(wake) {
		t.Fatalf("after reading the row: state %s, parked run woken %v; want running, true", b.State(), isClosed(wake))
	}
	b.onBackplaneEvent(busEvent("resume"))
	if isClosed(b.PauseCh()) {
		t.Error("the running replica's pause signal is raised")
	}
}

func busEvent(op string) coord.Event {
	payload, _ := json.Marshal(pauseBackplaneEvent{Op: op})
	return coord.Event{Topic: "loomcycle.pause", Payload: payload}
}

// The backplane drops messages while its connection is down.
func TestCluster_ALostMessageIsRepairedByThePoll(t *testing.T) {
	row, bus := newFakeRow(), &fakeBus{}
	bus.down.Store(true)
	a, b := replica(t, row, bus, never), replica(t, row, bus, 5*time.Millisecond)

	stop := b.PauseCh()
	mustPause(t, a)
	waitClosed(t, stop, "the replica never noticed a pause whose message was lost")
	wake := park(t, b, "r")
	mustResume(t, a)
	waitClosed(t, wake, "the replica never noticed a resume whose message was lost")
}

// Replicas pausing and resuming over each other must neither panic (a channel
// closed twice) nor end apart.
func TestCluster_InterleavedPausesAndResumesConverge(t *testing.T) {
	row, bus := newFakeRow(), &fakeBus{}
	ms := []*Manager{
		replica(t, row, bus, time.Millisecond),
		replica(t, row, bus, time.Millisecond),
		replica(t, row, bus, time.Millisecond),
	}
	var wg sync.WaitGroup
	for _, m := range ms {
		m.RegisterRun("busy") // never parks, so a pause waits out its bound
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 60 {
				if _, err := m.Pause(context.Background(), time.Millisecond); err != nil && !errors.Is(err, ErrAlreadyPausing) {
					t.Errorf("Pause: %v", err)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 200 {
				if _, err := m.Resume(context.Background()); err != nil && !errors.Is(err, ErrNotPaused) {
					t.Errorf("Resume: %v", err)
				}
				m.State()
			}
		}()
	}
	wg.Wait()

	for _, want := range []string{"paused", "running"} {
		if want == "paused" {
			_, _ = ms[0].Pause(context.Background(), time.Millisecond)
		} else {
			mustResume(t, ms[1])
		}
		if got := row.current(); got != want {
			t.Fatalf("the row = %s, want %s", got, want)
		}
		for i, m := range ms {
			if got := m.State().String(); got != want {
				t.Errorf("replica %d = %s, want %s", i, got, want)
			}
			if stopped := isClosed(m.PauseCh()); stopped != (want == "paused") {
				t.Errorf("replica %d is %s and its pause signal is raised = %v", i, want, stopped)
			}
		}
	}
}

func TestCluster_APauseTheRowCannotTakeChangesNothing(t *testing.T) {
	down := errors.New("database is down")
	for name, breakRow := range map[string]func(*fakeRow){
		"read":  func(r *fakeRow) { r.getErr = down },
		"write": func(r *fakeRow) { r.swapErr = down },
	} {
		t.Run(name, func(t *testing.T) {
			row, bus := newFakeRow(), &fakeBus{}
			m := replica(t, row, bus, never)
			row.with(breakRow)

			res, err := m.Pause(context.Background(), 50*time.Millisecond)
			if !errors.Is(err, down) || res.State != "running" {
				t.Errorf("Pause = %+v, %v; want running and the database's error", res, err)
			}
			if m.State() != StateRunning || isClosed(m.PauseCh()) {
				t.Errorf("after a failed pause: state %s, runs told to stop %v", m.State(), isClosed(m.PauseCh()))
			}
			if n := bus.published.Load(); n != 0 {
				t.Errorf("a failed pause was announced %d time(s)", n)
			}
			row.with(func(r *fakeRow) { r.getErr, r.swapErr = nil, nil })
			mustPause(t, m)
		})
	}
}

func TestCluster_AResumeTheRowCannotTakeChangesNothing(t *testing.T) {
	down := errors.New("database is down")
	for name, breakRow := range map[string]func(*fakeRow){
		"read":  func(r *fakeRow) { r.getErr = down },
		"write": func(r *fakeRow) { r.swapErr = down },
	} {
		t.Run(name, func(t *testing.T) {
			row, bus := newFakeRow(), &fakeBus{}
			m := replica(t, row, bus, never)
			mustPause(t, m)
			wake := park(t, m, "r")
			row.with(breakRow)
			sent := bus.published.Load()

			res, err := m.Resume(context.Background())
			if !errors.Is(err, down) || res.State != "paused" {
				t.Errorf("Resume = %+v, %v; want paused and the database's error", res, err)
			}
			if m.State() != StatePaused || isClosed(wake) {
				t.Errorf("after a failed resume: state %s, parked run woken %v", m.State(), isClosed(wake))
			}
			if n := bus.published.Load() - sent; n != 0 {
				t.Errorf("a failed resume was announced %d time(s)", n)
			}
			row.with(func(r *fakeRow) { r.getErr, r.swapErr = nil, nil })
			mustResume(t, m)
			waitClosed(t, wake, "the resume that worked did not wake the parked run")
		})
	}
}

// A read that began before this replica's write returns the row from before
// it. Applied, it would undo the pause here.
func TestCluster_AReadThatOverlapsAWriteIsDropped(t *testing.T) {
	row := newFakeRow()
	m := onRow(t, row)
	read, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	row.with(func(r *fakeRow) {
		r.onSwap = func() {
			row.with(func(r *fakeRow) {
				r.onSwap = nil
				r.onGet = func() { close(read); <-release }
			})
			go func() { defer close(done); _ = m.refresh(true) }()
			<-read
		}
	})
	mustPause(t, m)
	row.with(func(r *fakeRow) { r.onGet = nil })
	close(release)
	<-done
	if got := loadState(&m.state); got != StatePaused {
		t.Errorf("state after the stale read = %s, want paused", got)
	}
}

func TestCluster_OnlyOneOfTwoPausesWins(t *testing.T) {
	row := newFakeRow()
	m := onRow(t, row)
	row.with(func(r *fakeRow) {
		r.onSwap = func() {
			row.with(func(r *fakeRow) { r.onSwap = nil })
			row.set("pausing") // the other replica's, just before this one's
		}
	})
	res, err := m.Pause(context.Background(), 50*time.Millisecond)
	if !errors.Is(err, ErrAlreadyPausing) || res.State != "pausing" {
		t.Errorf("Pause = %+v, %v; want pausing and ErrAlreadyPausing", res, err)
	}
	if !isClosed(m.PauseCh()) {
		t.Error("the losing replica's runs were not told of the other's pause")
	}
}

// A replica that dies while its Pause waits leaves the row at pausing, which
// some replica must be able to lift.
func TestCluster_APauseLeftHalfDoneCanBeResumed(t *testing.T) {
	row := newFakeRow()
	m := onRow(t, row)
	row.set("pausing")
	if m.State() != StatePausing {
		t.Fatalf("state = %s, want pausing", m.State())
	}
	wake := park(t, m, "r")
	mustResume(t, m)
	if !isClosed(wake) || row.current() != "running" {
		t.Errorf("parked run woken %v, row %s; want true, running", isClosed(wake), row.current())
	}
}

func TestManager_AResumeWaitsForThisReplicasOwnPause(t *testing.T) {
	m, _, cleanup := newTestManager(t)
	defer cleanup()
	m.RegisterRun("busy")
	stop := m.PauseCh()
	done := make(chan struct{})
	go func() { defer close(done); _, _ = m.Pause(context.Background(), 10*time.Second) }()
	<-stop
	if _, err := m.Resume(context.Background()); !errors.Is(err, ErrNotPaused) {
		t.Errorf("Resume while Pause waits = %v, want ErrNotPaused", err)
	}
	m.DeregisterRun("busy")
	<-done
	mustResume(t, m)
}

// A pause another replica lifts while this one still waits for a run to park
// ends then, and does not write "paused" over the resume.
func TestCluster_APauseLiftedElsewhereEndsTheWait(t *testing.T) {
	row, bus := newFakeRow(), &fakeBus{}
	a, b := replica(t, row, bus, never), replica(t, row, bus, never)
	a.RegisterRun("busy")
	stop := b.PauseCh()
	type answer struct {
		res PauseResult
		err error
	}
	got := make(chan answer, 1)
	go func() {
		res, err := a.Pause(context.Background(), 5*time.Minute)
		got <- answer{res, err}
	}()
	waitClosed(t, stop, "the pause never reached the other replica")
	mustResume(t, b)
	select {
	case ans := <-got:
		if ans.err != nil || ans.res.State != "running" || len(ans.res.Warnings) == 0 {
			t.Errorf("Pause = %+v, %v; want running with a warning", ans.res, ans.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Pause still waits for a pause that was lifted")
	}
	if row.current() != "running" {
		t.Errorf("the row = %s, want running", row.current())
	}
}

// An end written before its open would leave the pause open on the record for
// good, and the run's timeout_ms would never run out.
func TestCluster_APauseIsNeverEndedOnARecordBeforeItIsOpened(t *testing.T) {
	row := newFakeRow()
	m := onRow(t, row)
	var mu sync.Mutex
	var writes []string
	m.SetRunPauseRecorder(func(_ context.Context, _ string, _, until time.Time) error {
		op := "end"
		if until.IsZero() {
			op = "open"
			time.Sleep(20 * time.Millisecond) // a slow first write
		}
		mu.Lock()
		defer mu.Unlock()
		writes = append(writes, op)
		return nil
	})
	m.RegisterRun("r")
	for range 3 {
		row.set("paused")
		m.State()
		row.set("running")
		m.State()
	}
	<-lastRecorded(m)
	if want := []string{"open", "end", "open", "end", "open", "end"}; !slices.Equal(writes, want) {
		t.Errorf("writes = %v, want %v", writes, want)
	}
}

func lastRecorded(m *Manager) <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recordDone
}

func TestCluster_TheListenerSurvivesAPanic(t *testing.T) {
	row, bus := newFakeRow(), &fakeBus{}
	m := replica(t, row, bus, never)
	stop := m.PauseCh()
	panicked := make(chan struct{})
	row.with(func(r *fakeRow) {
		r.onGet = func() {
			row.with(func(r *fakeRow) { r.onGet = nil })
			close(panicked)
			panic("boom")
		}
	})
	_ = bus.Publish(context.Background(), "loomcycle.pause", busEvent("pause").Payload)
	waitClosed(t, panicked, "the message was not handled")
	row.set("paused")
	_ = bus.Publish(context.Background(), "loomcycle.pause", busEvent("pause").Payload)
	waitClosed(t, stop, "no message is handled after one that panicked")
}

// While the row cannot be read a replica serves the state it last knew.
func TestCluster_AnUnreadableRowKeepsTheLastState(t *testing.T) {
	row := newFakeRow()
	m := onRow(t, row)
	mustPause(t, m)
	row.with(func(r *fakeRow) { r.getErr = errors.New("database is down") })
	if got := m.State(); got != StatePaused {
		t.Errorf("state = %s, want paused", got)
	}
}

func TestCluster_MalformedMessagesAreIgnored(t *testing.T) {
	row := newFakeRow()
	m := onRow(t, row)
	row.with(func(r *fakeRow) { r.onGet = func() { t.Error("a malformed message was acted on") } })
	m.onBackplaneEvent(coord.Event{Payload: []byte("not json")})
	m.onBackplaneEvent(busEvent("neither"))
}

func TestManager_State_SingleReplicaPathUnchanged(t *testing.T) {
	// With no SetRuntimeStateStore call there is no row to read, write or
	// announce: Pause and Resume work on the in-process state alone.
	m, _, cleanup := newTestManager(t)
	defer cleanup()
	mustPause(t, m)
	if got := m.State(); got != StatePaused {
		t.Errorf("single-replica State() = %s, want paused", got)
	}
	mustResume(t, m)
	if got := m.State(); got != StateRunning {
		t.Errorf("single-replica State() = %s, want running", got)
	}
}

func TestParseRuntimeState(t *testing.T) {
	cases := map[string]RuntimeState{
		"running": StateRunning,
		"pausing": StatePausing,
		"paused":  StatePaused,
		"":        StateRunning, // defensive
		"garbage": StateRunning, // defensive
	}
	for input, want := range cases {
		if got := parseRuntimeState(input); got != want {
			t.Errorf("parseRuntimeState(%q) = %s, want %s", input, got, want)
		}
	}
}

// Sentinel: SubscribeBackplane returns the subscribe error.
type errBackplane struct{ err error }

func (e *errBackplane) Publish(context.Context, string, []byte) error { return nil }
func (e *errBackplane) Subscribe(context.Context, string) (<-chan coord.Event, error) {
	return nil, e.err
}
func (e *errBackplane) Close() error { return nil }

func TestManager_SubscribeBackplane_PropagatesSubscribeError(t *testing.T) {
	m := NewManager(nil, 0)
	want := errors.New("simulated")
	if err := m.SubscribeBackplane(context.Background(), &errBackplane{err: want}); !errors.Is(err, want) {
		t.Fatalf("SubscribeBackplane = %v, want the subscribe error", err)
	}
}
