package teamrun

import (
	"context"
	"errors"
	"testing"
	"time"
)

// changingSource is mutableSource with the change signal the run's live set has.
type changingSource struct {
	*mutableSource
	ch chan struct{}
}

func newChangingSource() *changingSource {
	return &changingSource{mutableSource: newMutableSource(), ch: make(chan struct{})}
}

func (c *changingSource) Changed() <-chan struct{} {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ch
}

func (c *changingSource) replace(state string, phases ...BreakpointPhase) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = map[string]map[BreakpointPhase]bool{state: {}}
	for _, p := range phases {
		c.at[state][p] = true
	}
	close(c.ch)
	c.ch = make(chan struct{})
}

// parkedAsk is an operator who never answers: it returns only when its ctx
// ends, and reads the cause the way the TeamDef tool's ask does.
func parkedAsk(parked chan<- struct{}) BreakpointFunc {
	return func(ctx context.Context, _ Breakpoint) (BreakDecision, error) {
		parked <- struct{}{}
		<-ctx.Done()
		if errors.Is(context.Cause(ctx), ErrDisarmed) {
			return BreakDecision{Action: BreakContinue}, nil
		}
		return BreakDecision{Action: BreakAbort}, nil
	}
}

func startParked(t *testing.T, ctx context.Context, src BreakpointSource, spawn *countingSpawn) (parked chan struct{}, done chan error) {
	t.Helper()
	parked, done = make(chan struct{}, 4), make(chan error, 1)
	r := starterRunner(threeMessages(), textSpawn(spawn.fn))
	WithBreakpoints(src, parkedAsk(parked))(r)
	go func() {
		_, err := r.RunHandler(ctx, starterState(), &Task{Input: "go", WalkID: "wlk_t"})
		done <- err
	}()
	select {
	case <-parked:
	case <-time.After(5 * time.Second):
		t.Fatal("the walk never paused")
	}
	return parked, done
}

// Disarming the pause a walk is parked at lets the walk go on, with nobody
// answering. It used to stay parked until the ask was answered as well.
func TestBreakpoint_DisarmingWhileParkedReleasesTheWave(t *testing.T) {
	src := newChangingSource()
	src.arm("wave", BeforeDispatch)
	spawn := &countingSpawn{}
	_, done := startParked(t, context.Background(), src, spawn)

	src.replace("wave") // armed for nothing

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("disarming ended the walk: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the walk is still parked at a pause that is no longer armed")
	}
	if spawn.count() != 3 {
		t.Errorf("spawned %d, want the whole wave of 3", spawn.count())
	}
}

// A change that keeps this pause armed keeps the walk parked, on the same ask.
func TestBreakpoint_AChangeThatKeepsThePauseLeavesTheWalkParked(t *testing.T) {
	src := newChangingSource()
	src.arm("wave", BeforeDispatch)
	spawn := &countingSpawn{}
	ctx, cancel := context.WithCancel(context.Background())
	parked, done := startParked(t, ctx, src, spawn)

	src.replace("wave", BeforeDispatch, Review)

	select {
	case err := <-done:
		t.Fatalf("a still-armed pause was released: %v", err)
	case <-parked:
		t.Fatal("the operator was asked again")
	case <-time.After(100 * time.Millisecond):
	}
	// The walk's own cancel is not a disarm: nothing is dispatched.
	cancel()
	if err := <-done; err == nil || spawn.count() != 0 {
		t.Errorf("cancelled while parked: err=%v, %d spawned; want an error and none", err, spawn.count())
	}
}
