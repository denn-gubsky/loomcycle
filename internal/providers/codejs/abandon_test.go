package codejs

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2"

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
	p := New(Config{CodeRoot: root, RunTimeout: 50 * time.Millisecond})
	start := time.Now()
	got := runErr(t, p, providers.RunMeta{AgentName: "stuck", StartedAt: start})
	endsSoon(t, start)
	if !strings.Contains(got, "code_agent_timeout") {
		t.Errorf("error = %q, want code_agent_timeout", got)
	}
	if n := p.bodies.Abandoned(); n != 1 {
		t.Errorf("%d abandoned bodies counted, want 1", n)
	}
}

func TestCodeJS_CancelEndsATurnStuckInAMatch(t *testing.T) {
	root := writeAgent(t, "stuck", slowMatch+`; function run(){ return {}; }`)
	p := New(Config{CodeRoot: root, RunTimeout: time.Minute})
	start := time.Now()
	ctx, cancel := context.WithCancel(providers.WithRunMeta(context.Background(), providers.RunMeta{AgentName: "stuck", StartedAt: start}))
	time.AfterFunc(50*time.Millisecond, cancel)
	defer cancel()
	ch, err := p.Call(ctx, providers.Request{Model: "code-js"})
	if err != nil {
		t.Fatal(err)
	}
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

// An ordinary loop stops at the interrupt, so nothing is left running.
func TestCodeJS_AnInterruptedLoopIsNotAbandoned(t *testing.T) {
	root := writeAgent(t, "spin", `function run(){ while(true){} }`)
	p := New(Config{CodeRoot: root, RunTimeout: 50 * time.Millisecond})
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
	if matchTimeout <= maxTurn+abandonGrace {
		t.Errorf("a match ends after %s, before its turn is abandoned at %s", matchTimeout, maxTurn+abandonGrace)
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
