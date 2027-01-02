package http

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// fakeLeases is a cluster's leases: the latest epoch of each name.
type fakeLeases struct {
	mu     sync.Mutex
	epoch  int64
	latest map[string]*fakeLease // by name; removed when let go
}

type fakeLease struct {
	of             *fakeLeases
	fence          store.LeaseFence
	onLost         func()
	lost, released bool
}

func (l *fakeLeases) TryLock(ctx context.Context, id string) (func(), bool) {
	lease, ok := l.TakeLease(ctx, id, nil)
	if !ok {
		return nil, false
	}
	return lease.Release, true
}

func (l *fakeLeases) TakeLease(_ context.Context, id string, onLost func()) (sessionLease, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.latest[id]; e != nil && !e.lost {
		return nil, false
	}
	l.epoch++
	e := &fakeLease{of: l, fence: store.LeaseFence{Name: id, Epoch: l.epoch}, onLost: onLost}
	l.latest[id] = e
	return e, true
}

func (e *fakeLease) Fence() (store.LeaseFence, bool) {
	e.of.mu.Lock()
	defer e.of.mu.Unlock()
	return e.fence, !e.released
}

func (e *fakeLease) Lost() bool {
	e.of.mu.Lock()
	defer e.of.mu.Unlock()
	return e.lost
}

func (e *fakeLease) Release() {
	e.of.mu.Lock()
	defer e.of.mu.Unlock()
	if e.lost {
		return
	}
	e.released = true
	if e.of.latest[e.fence.Name] == e {
		delete(e.of.latest, e.fence.Name)
	}
}

func (e *fakeLease) TakenOver() {
	e.of.mu.Lock()
	told := e.lost
	e.lost = true
	e.of.mu.Unlock()
	if !told {
		go e.onLost()
	}
}

// steal gives the session's lease to another replica; its holder hears nothing.
func (l *fakeLeases) steal(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.epoch++
	l.latest[id] = &fakeLease{of: l, fence: store.LeaseFence{Name: id, Epoch: l.epoch}}
}

// lose makes the session's holder lose its lease, which nobody takes.
func (l *fakeLeases) lose(t *testing.T, id string) {
	t.Helper()
	l.mu.Lock()
	e := l.latest[id]
	if e == nil {
		l.mu.Unlock()
		t.Fatalf("nobody holds session %s", id)
	}
	e.lost = true
	l.mu.Unlock()
	e.onLost()
}

// fencingStore refuses a write whose fence is not the latest taking, as
// Postgres does, and notes which writes carried one.
type fencingStore struct {
	store.Store
	leases *fakeLeases
	mu     sync.Mutex
	fenced map[string]int // event type, or "finish" → writes with a fence
	plain  map[string]int
}

func (s *fencingStore) check(ctx context.Context, what string) error {
	f, ok := store.LeaseFenceFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !ok {
		s.plain[what]++
		return nil
	}
	s.fenced[what]++
	s.leases.mu.Lock()
	defer s.leases.mu.Unlock()
	if e := s.leases.latest[f.Name]; e == nil || e.fence != f {
		return store.ErrLeaseLost
	}
	return nil
}

func (s *fencingStore) AppendEvent(ctx context.Context, runID, typ string, payload []byte) error {
	if err := s.check(ctx, typ); err != nil {
		return err
	}
	return s.Store.AppendEvent(ctx, runID, typ, payload)
}

func (s *fencingStore) FinishRun(ctx context.Context, runID string, status store.RunStatus, stopReason string, usage store.Usage, errMsg string) error {
	if err := s.check(ctx, "finish"); err != nil {
		return err
	}
	return s.Store.FinishRun(ctx, runID, status, stopReason, usage, errMsg)
}

func (s *fencingStore) counts(what string) (fenced, plain int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fenced[what], s.plain[what]
}

func sessionLeaseServer(t *testing.T) (*goldenServer, *fakeLeases, *fencingStore) {
	t.Helper()
	// SQLite: the Postgres store checks a fence against its lease table, where
	// these fake leases have no rows.
	g := newGoldenServer(t, goldenOpts{sqlite: true})
	leases := &fakeLeases{latest: map[string]*fakeLease{}}
	fs := &fencingStore{Store: g.st, leases: leases, fenced: map[string]int{}, plain: map[string]int{}}
	g.srv.sessionLockPG = leases
	g.srv.store.(*traceFilterStore).Store = fs
	return g, leases, fs
}

// A turn's events and end carry the session's lease; what a run writes while
// parked, having let the lease go, carries none.
func TestSessionLease_ATurnsWritesAreFencedAndAParkedRunsAreNot(t *testing.T) {
	g, leases, fs := sessionLeaseServer(t)
	sid := g.completedSession("term")
	if f, _ := fs.counts("finish"); f != 0 {
		t.Fatal("a session's first run, which holds no lock, was fenced")
	}
	chat := g.post("/v1/sessions/"+sid+"/messages", goldenMsgBody("hi again", `"interactive":true`))
	agentID, runID, _ := chat.ids(t)
	chat.until(t, "awaiting_input", 1)
	if f, p := fs.counts("text"); f == 0 {
		t.Errorf("the turn's text: %d fenced, %d plain writes", f, p)
	}
	waitFor(t, "the parked chat to let its lease go", func() bool {
		leases.mu.Lock()
		defer leases.mu.Unlock()
		return len(leases.latest) == 0
	})
	g.srv.cancelReg.CancelLocalRun(agentID, runID, "test")
	waitRunStatus(t, g.st, runID, store.RunCancelled)

	r := g.post("/v1/sessions/"+sid+"/messages", goldenMsgBody("once more", ""))
	_, second, _ := r.ids(t)
	r.drain(t)
	waitRunStatus(t, g.st, second, store.RunCompleted)
	if f, _ := fs.counts("finish"); f != 1 {
		t.Errorf("%d fenced ends, want the one of the run that ended during its turn", f)
	}
}

// A lost lease stops an interactive run's turn, and the run parks: its next
// turn takes the session back.
func TestSessionLease_ALostLeaseStopsAnInteractiveTurnAndParksTheRun(t *testing.T) {
	g, leases, _ := sessionLeaseServer(t)
	sid := g.completedSession("term")
	chat := g.post("/v1/sessions/"+sid+"/messages", goldenMsgBody("HOLD this turn", `"interactive":true`))
	_, runID, _ := chat.ids(t)
	chat.until(t, "text", 1)
	leases.lose(t, sid)
	chat.until(t, "awaiting_input", 1)
	run, err := g.st.GetRun(context.Background(), runID)
	if err != nil || run.Status != store.RunRunning {
		t.Fatalf("the run reads %s (%v), want running and parked", run.Status, err)
	}
	g.post("/v1/runs/"+runID+"/input", `{"text":"go on"}`).drain(t)
	chat.until(t, "awaiting_input", 2)
}

// A lost lease cancels a run that has no turn to stop alone. Nobody took the
// session, so its end is still recorded.
func TestSessionLease_ALostLeaseCancelsARunAndItsEndIsRecorded(t *testing.T) {
	g, leases, _ := sessionLeaseServer(t)
	sid := g.completedSession("plain")
	r := g.post("/v1/sessions/"+sid+"/messages", goldenMsgBody("HOLD this turn", ""))
	_, runID, _ := r.ids(t)
	r.until(t, "text", 1)
	leases.lose(t, sid)
	r.drain(t)
	waitRunStatus(t, g.st, runID, store.RunCancelled)
	run, err := g.st.GetRun(context.Background(), runID)
	if err != nil || !strings.Contains(run.StopReason+run.ErrorMsg, "lock on its session was lost") {
		t.Errorf("ended %q / %q (%v), want the lost lock named", run.StopReason, run.ErrorMsg, err)
	}
}

// Once another replica has taken the session, neither an event nor the end of
// the run that lost it is stored, so it cannot end a run a second time.
func TestSessionLease_AfterATakeoverTheOldRunsWritesAreRefused(t *testing.T) {
	g, leases, fs := sessionLeaseServer(t)
	sid := g.completedSession("plain")
	r := g.post("/v1/sessions/"+sid+"/messages", goldenMsgBody("HOLD this turn", ""))
	_, runID, _ := r.ids(t)
	r.until(t, "text", 1)
	leases.steal(sid)
	// The first refused write stops the turn: the gate stays shut, so nothing
	// else ends it.
	late := func() error { return g.srv.store.AppendEvent(context.Background(), runID, "text", []byte(`{}`)) }
	if err := late(); !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("an append after the takeover: %v, want ErrLeaseLost", err)
	}
	r.drain(t)
	waitFor(t, "the run to let its session go", func() bool { return g.srv.sessionRuns.idle(sid) })
	if err := late(); !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("a late append: %v, want ErrLeaseLost", err)
	}
	if run, err := g.st.GetRun(context.Background(), runID); err != nil || run.Status != store.RunRunning {
		t.Errorf("the run reads %s (%v), want running: its end was refused", run.Status, err)
	}
	if f, p := fs.counts("finish"); f != 1 || p != 1 {
		t.Errorf("ends tried: %d fenced, %d plain; want one refused try, not repeated (and the seed run's)", f, p)
	}
}

func (rs *sessionRunSet) idle(sessionID string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return len(rs.runs[sessionID]) == 0
}
