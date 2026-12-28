package codejs

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/dop251/goja"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// slowMatch is one regular-expression match of some 20 seconds, which goja
// cannot interrupt. The lookahead makes goja use its backtracking engine.
const slowMatch = `/^(?=a)(a+)+$/.test("a".repeat(28) + "b")`

// endsSoon fails the test when the turn that began at start was not left within
// seconds of the interrupt.
func endsSoon(t *testing.T, start time.Time) {
	t.Helper()
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") != "" {
		return
	}
	if took := time.Since(start); took > abandonGrace+5*time.Second {
		t.Errorf("the turn took %s, want it left about %s after the interrupt", took, abandonGrace)
	}
}

func TestCodeJS_BudgetEndsATurnStuckInAMatch(t *testing.T) {
	root := writeAgent(t, "stuck", `function run(){ return {final_text: String(`+slowMatch+`)}; }`)
	// On a busy machine the budget may end before the body reaches the match.
	// The body is then stopped, not abandoned, and shows nothing: try a larger one.
	for budget := 20 * time.Millisecond; ; budget *= 2 {
		p := New(Config{CodeRoot: root, RunTimeout: budget})
		p.bodies = NewPool(4, 4)
		start := time.Now()
		got := runErr(t, p, providers.RunMeta{AgentName: "stuck", StartedAt: start})
		if !strings.Contains(got, "code_agent_timeout") {
			t.Fatalf("error = %q, want code_agent_timeout", got)
		}
		if p.bodies.Abandoned() == 1 {
			endsSoon(t, start.Add(budget))
			return
		}
		if budget > 20*time.Second {
			t.Fatal("no body was abandoned")
		}
	}
}

func TestCodeJS_CancelEndsATurnStuckInAMatch(t *testing.T) {
	root := writeAgent(t, "stuck", slowMatch+`; function run(){ return {}; }`)
	p := New(Config{CodeRoot: root, RunTimeout: time.Minute})
	p.bodies = NewPool(4, 4)
	ctx, cancel := context.WithCancel(providers.WithRunMeta(context.Background(), providers.RunMeta{AgentName: "stuck", StartedAt: time.Now()}))
	defer cancel()
	before := matching()
	ch, err := p.Call(ctx, providers.Request{Model: "code-js"})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); matching() == before; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the body never reached the match")
		}
	}
	start := time.Now()
	cancel()
	var got string
	for ev := range ch {
		got += ev.Error
	}
	endsSoon(t, start)
	if !strings.Contains(got, "code_agent_cancelled") {
		t.Errorf("error = %q, want code_agent_cancelled", got)
	}
	if n := p.bodies.Abandoned(); n != 1 {
		t.Errorf("%d abandoned bodies counted, want 1", n)
	}
}

// matching is how many goroutines are inside a regular-expression match.
func matching() int {
	buf := make([]byte, 4<<20)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "regexp2.(*Regexp).run(")
}

// The limit is on the JavaScript between two tool calls. A turn runs the code
// of every turn before it again, so a limit on the turn would end a long run
// none of whose stretches is long.
func TestCodeJS_TheStretchLimitStartsAgainAtEveryToolCall(t *testing.T) {
	p := New(Config{})
	p.maxStretch = 20 * time.Millisecond
	const lastCall = 300 * time.Millisecond // run() made its last call this long into the turn
	state := &replayState{rt: goja.New(), begun: time.Now(), recorded: []toolRecord{{name: "Ping", input: []byte("{}")}}}
	time.Sleep(time.Millisecond)
	if _, _, _ = state.emit("Ping", []byte("{}")); state.lastCall.Load() == 0 {
		t.Error("a replayed call does not start the time again")
	}
	state.lastCall.Store(int64(lastCall))
	interrupted := make(chan struct{})
	p.interruptWatch(context.Background(), state, nil, interrupted, time.Hour)
	if took := time.Since(state.begun); took < lastCall+p.maxStretch {
		t.Errorf("stopped %s into the turn, want no sooner than %s after the last call", took, p.maxStretch)
	}
	if got := state.interruptCause(); got != causeStretchLimit {
		t.Errorf("cause = %v, want the stretch limit", got)
	}

	p = New(Config{CodeRoot: writeAgent(t, "spin", `function run(){ while(true){} }`)})
	p.maxStretch = 50 * time.Millisecond
	got := runErr(t, p, providers.RunMeta{AgentName: "spin", StartedAt: time.Now()})
	if !strings.Contains(got, "without a tool call") {
		t.Errorf("error = %q, want it to name the limit", got)
	}
}

func TestCodeJS_ATenantAtItsLimitIsRefusedAndNoOtherIs(t *testing.T) {
	p := New(Config{CodeRoot: writeAgent(t, "ok", `function run(){ return {final_text: "ran"}; }`)})
	if p.bodies != AgentPool() {
		t.Error("the provider has a pool of its own")
	}
	p.bodies = NewPool(2, 8)
	release, interrupted := make(chan struct{}), make(chan struct{})
	defer close(release)
	close(interrupted)
	var wg sync.WaitGroup
	for range 2 {
		slot, err := p.bodies.Acquire(context.Background(), "a", 0)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() { _ = slot.Run(context.Background(), "test", interrupted, func() { <-release }) })
	}
	wg.Wait()
	if got := runErr(t, p, providers.RunMeta{AgentName: "ok", TenantID: "a", StartedAt: time.Now()}); !strings.Contains(got, "code_agent_refused") || !strings.Contains(got, "restarts") {
		t.Errorf("tenant a: error = %q, want a refusal", got)
	}
	if got := runErr(t, p, providers.RunMeta{AgentName: "ok", TenantID: "b", StartedAt: time.Now()}); got != "" {
		t.Errorf("tenant b: error = %q, want none", got)
	}
}

// The slot is taken before a body starts, so bodies admitted together cannot
// pass the limits when they are all abandoned later.
func TestPool_LimitsHoldForRunningBodies(t *testing.T) {
	p := NewPool(2, 3)
	take := func(tenant string) (*Slot, error) { return p.Acquire(context.Background(), tenant, time.Millisecond) }
	var slots []*Slot
	for _, tenant := range []string{"a", "a", "b"} {
		s, err := take(tenant)
		if err != nil {
			t.Fatal(err)
		}
		slots = append(slots, s)
	}
	for _, tenant := range []string{"a", "b", "c"} {
		if _, err := take(tenant); !errors.Is(err, ErrNoSlot) {
			t.Errorf("tenant %s: err = %v, want %v", tenant, err, ErrNoSlot)
		}
	}
	slots[2].Close()
	if _, err := take("a"); !errors.Is(err, ErrNoSlot) {
		t.Errorf("tenant a passed its own limit: %v", err)
	}
	// A waiter gets the slot of a body that ends.
	got := make(chan error, 1)
	go func() {
		_, err := p.Acquire(context.Background(), "a", time.Minute)
		got <- err
	}()
	if err := slots[0].Run(context.Background(), "test", nil, func() {}); err != nil {
		t.Fatal(err)
	}
	slots[0].Close() // nothing after Run
	if err := <-got; err != nil {
		t.Errorf("the waiter got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Acquire(ctx, "a", time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the cancel", err)
	}
	slots[1].Close()
	if p.all.running != 1 || len(p.tenants) != 1 {
		t.Errorf("%d running, %d tenants, want 1 and 1", p.all.running, len(p.tenants))
	}
}

// An ordinary loop stops at the interrupt, so nothing is left running.
func TestCodeJS_AnInterruptedLoopIsNotAbandoned(t *testing.T) {
	root := writeAgent(t, "spin", `function run(){ while(true){} }`)
	p := New(Config{CodeRoot: root, RunTimeout: 50 * time.Millisecond})
	p.bodies = NewPool(4, 4)
	got := runErr(t, p, providers.RunMeta{AgentName: "spin", StartedAt: time.Now()})
	if !strings.Contains(got, "code_agent_timeout") {
		t.Errorf("error = %q, want code_agent_timeout", got)
	}
	if n := p.bodies.Abandoned(); n != 0 {
		t.Errorf("%d abandoned bodies counted, want 0", n)
	}
}

// A match that times out reads as "no match" to the body, so it must not
// happen while the body may still act on it; and it must happen at some time,
// or an abandoned match could hold a core for good.
func TestMatchTimeout_EndsOnlyAnAbandonedMatch(t *testing.T) {
	if regexp2.DefaultMatchTimeout != matchTimeout {
		t.Errorf("the engine's default timeout is %s, want %s", regexp2.DefaultMatchTimeout, matchTimeout)
	}
	if matchTimeout <= maxStretch+abandonGrace {
		t.Errorf("a match ends after %s, before its turn is abandoned at %s", matchTimeout, maxStretch+abandonGrace)
	}
}

func TestPool_ABodyHoldsItsSlotUntilItEnds(t *testing.T) {
	p := NewPool(1, 1)
	slot, err := p.Acquire(context.Background(), "a", 0)
	if err != nil {
		t.Fatal(err)
	}
	release, interrupted := make(chan struct{}), make(chan struct{})
	close(interrupted)
	if err := slot.Run(context.Background(), "test", interrupted, func() { <-release }); err != ErrAbandoned {
		t.Fatalf("err = %v, want ErrAbandoned", err)
	}
	slot.Close()
	if n := p.Abandoned(); n != 1 {
		t.Errorf("%d counted while the body runs, want 1", n)
	}
	if _, err := p.Acquire(context.Background(), "b", time.Minute); !errors.Is(err, ErrNoSlot) {
		t.Errorf("err = %v, want %v at once", err, ErrNoSlot)
	}
	close(release)
	for deadline := time.Now().Add(30 * time.Second); p.Abandoned() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the body ended and is still counted")
		}
	}
	if _, err := p.Acquire(context.Background(), "a", 0); err != nil {
		t.Errorf("the body ended and still holds its slot: %v", err)
	}
}

func TestSlot_APanicIsAnError(t *testing.T) {
	p := NewPool(1, 1)
	slot, err := p.Acquire(context.Background(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := slot.Run(context.Background(), "test", nil, func() { panic("boom") }); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v, want the panic", err)
	}
	if p.all.running != 0 {
		t.Error("the slot was not given back")
	}
}
