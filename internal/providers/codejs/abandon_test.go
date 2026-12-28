package codejs

import (
	"context"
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
		p.bodies = new(Abandoner)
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
	p.bodies = new(Abandoner)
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

func TestCodeJS_TooManyAbandonedBodiesRefuseTheNext(t *testing.T) {
	root := writeAgent(t, "ok", `function run(){ return {final_text: "ran"}; }`)
	p := New(Config{CodeRoot: root})
	if p.bodies != ProcessBodies() {
		t.Error("the provider has a count of its own")
	}
	p.bodies = new(Abandoner)
	release := make(chan struct{})
	defer close(release)
	interrupted := make(chan struct{})
	close(interrupted)
	var wg sync.WaitGroup
	for range maxAbandoned {
		wg.Go(func() { _ = p.bodies.Run(context.Background(), "test", interrupted, func() { <-release }) })
	}
	wg.Wait()
	got := runErr(t, p, providers.RunMeta{AgentName: "ok", StartedAt: time.Now()})
	if !strings.Contains(got, "code_agent_refused") || !strings.Contains(got, "restarts") {
		t.Errorf("error = %q, want a refusal", got)
	}
}

// An ordinary loop stops at the interrupt, so nothing is left running.
func TestCodeJS_AnInterruptedLoopIsNotAbandoned(t *testing.T) {
	root := writeAgent(t, "spin", `function run(){ while(true){} }`)
	p := New(Config{CodeRoot: root, RunTimeout: 50 * time.Millisecond})
	p.bodies = new(Abandoner)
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

func TestAbandoner_CountsUntilTheBodyEnds(t *testing.T) {
	var a Abandoner
	release := make(chan struct{})
	interrupted := make(chan struct{})
	close(interrupted)
	if err := a.Run(context.Background(), "test", interrupted, func() { <-release }); err != ErrAbandoned {
		t.Fatalf("err = %v, want ErrAbandoned", err)
	}
	if n := a.Abandoned(); n != 1 {
		t.Errorf("%d counted while the body runs, want 1", n)
	}
	close(release)
	for deadline := time.Now().Add(30 * time.Second); a.Abandoned() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the body ended and is still counted")
		}
	}
}

func TestAbandoner_APanicIsAnError(t *testing.T) {
	var a Abandoner
	err := a.Run(context.Background(), "test", nil, func() { panic("boom") })
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v, want the panic", err)
	}
}
