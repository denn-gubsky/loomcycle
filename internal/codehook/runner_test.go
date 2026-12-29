package codehook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/providers/codeslots"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// fakeInterruption records every call and answers from a script.
type fakeInterruption struct {
	mu       sync.Mutex
	inputs   []string
	policies []tools.InterruptionPolicyValue
	answer   func(n int, input string) tools.Result
	delay    time.Duration
}

func (f *fakeInterruption) Name() string                 { return "Interruption" }
func (f *fakeInterruption) Description() string          { return "" }
func (f *fakeInterruption) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (f *fakeInterruption) Execute(ctx context.Context, in json.RawMessage) (tools.Result, error) {
	f.mu.Lock()
	n := len(f.inputs)
	f.inputs = append(f.inputs, string(in))
	f.policies = append(f.policies, tools.PolicyOf(ctx).Interruption.Load())
	f.mu.Unlock()
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return tools.Result{IsError: true, Text: "interruption cancelled"}, nil
		}
	}
	return f.answer(n, string(in)), nil
}

func answered(a string) tools.Result {
	b, _ := json.Marshal(map[string]string{"interrupt_id": "int_1", "answer": a})
	return tools.Result{Text: string(b)}
}

func codeHook(code string) *hooks.Hook {
	return &hooks.Hook{ID: "hook_1", Owner: "ops", Name: "gate", Phase: hooks.PhasePre, Code: code, Timeout: time.Second}
}

func preCall(tool, input string) hooks.PreHookCall {
	return hooks.PreHookCall{Phase: hooks.PhasePre, Agent: "a", RunContext: hooks.RunContext{RunID: "r1"},
		ToolCall: hooks.ToolCall{ID: "t1", Name: tool, Input: json.RawMessage(input)}}
}

// A body decides from the event it is given: the tool, its input, the event
// name.
func TestRunner_TheBodyDecidesFromTheEvent(t *testing.T) {
	r := New(nil, nil)
	h := codeHook(`function hook(ev) {
		if (ev.event !== "pre_tool_use") return {decision: "deny", reason: "wrong event " + ev.event};
		if (ev.tool_call.input.path === "/etc/passwd") return {decision: "deny", reason: "not " + ev.tool_call.name};
		return {updated_input: {path: "/safe" + ev.tool_call.input.path}};
	}`)
	got, err := r.Run(context.Background(), h, "pre_tool_use", preCall("Read", `{"path":"/etc/passwd"}`))
	if err != nil || got.Decision != "deny" || got.Reason != "not Read" {
		t.Fatalf("deny: got %+v, %v", got, err)
	}
	got, err = r.Run(context.Background(), h, "pre_tool_use", preCall("Read", `{"path":"/tmp/x"}`))
	if err != nil || string(got.UpdatedInput) != `{"path":"/safe/tmp/x"}` {
		t.Fatalf("rewrite: got %+v (%s), %v", got, got.UpdatedInput, err)
	}
}

// A body that asks holds the call until the answer arrives, then decides on
// it. The ask runs under the hook's own grant — the agent's policy on ctx is
// not what lets it ask.
func TestRunner_AnAskHoldsTheCallAndTheAnswerDecides(t *testing.T) {
	f := &fakeInterruption{answer: func(int, string) tools.Result { return answered("deny") }}
	r := New(f, nil)
	h := codeHook(`function hook(ev) {
		var a = Interruption.ask({question: "Allow " + ev.tool_call.name + "?", options: ["allow", "deny"]});
		return a === "allow" ? {decision: "allow"} : {decision: "deny", reason: "operator said " + a};
	}`)
	ctx := tools.WithRunPolicy(context.Background(), tools.RunPolicy{Interruption: tools.NewInterruptionPolicyHolder(tools.InterruptionPolicyValue{Enabled: false, MaxPending: 3})})
	got, err := r.Run(ctx, h, "pre_tool_use", preCall("HTTP", `{}`))
	if err != nil || got.Decision != "deny" || got.Reason != "operator said deny" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if len(f.inputs) != 1 || !strings.Contains(f.inputs[0], `"op":"ask"`) || !strings.Contains(f.inputs[0], `"question":"Allow HTTP?"`) {
		t.Fatalf("asks = %v", f.inputs)
	}
	p := f.policies[0]
	if !p.Enabled || len(p.Kinds) != 1 || p.Kinds[0] != "question" || p.MaxPending != 3 {
		t.Errorf("the ask ran under %+v, want the hook's own grant keeping the run's pending cap", p)
	}
}

// Each answer is asked for once: a later run of the body replays the answers
// it already has instead of asking again.
func TestRunner_EarlierAnswersAreReplayedNotAskedAgain(t *testing.T) {
	f := &fakeInterruption{answer: func(n int, _ string) tools.Result { return answered([]string{"yes", "no"}[n]) }}
	r := New(f, nil)
	h := codeHook(`function hook(ev) {
		var a = Interruption.ask({question: "first"});
		var b = Interruption.ask({question: "second"});
		return {decision: "deny", reason: a + "/" + b};
	}`)
	got, err := r.Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
	if err != nil || got.Reason != "yes/no" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if len(f.inputs) != 2 {
		t.Errorf("asked %d times, want 2: %v", len(f.inputs), f.inputs)
	}
}

// The time a person takes to answer is not the hook's timeout: that bounds
// each run of the code.
func TestRunner_TheWaitForAnAnswerIsNotCountedAgainstTheTimeout(t *testing.T) {
	f := &fakeInterruption{delay: 150 * time.Millisecond, answer: func(int, string) tools.Result { return answered("ok") }}
	r := New(f, nil)
	h := codeHook(`function hook(ev) { return {decision: "deny", reason: Interruption.ask({question: "q"})}; }`)
	h.Timeout = 20 * time.Millisecond
	got, err := r.Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
	if err != nil || got.Reason != "ok" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// The timeout does stop code that runs too long.
func TestRunner_TheTimeoutStopsALoopingBody(t *testing.T) {
	h := codeHook(`function hook(ev) { while (true) {} }`)
	h.Timeout = 20 * time.Millisecond
	_, err := New(nil, nil).Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("err = %v, want a timeout", err)
	}
}

// One regular-expression match of some 20 seconds, which goja cannot interrupt:
// the call and the registration are left soon after their time is up.
func TestRunner_ABodyStuckInAMatchIsAbandoned(t *testing.T) {
	const match = `/^(?=a)(a+)+$/.test("a".repeat(28) + "b")`
	bodies := codeslots.NewPool("hook", 2, 2)
	r := New(nil, &codeslots.Set{Hooks: bodies, Definitions: bodies})
	h := codeHook(`function hook(ev) { ` + match + ` }`)
	h.Timeout = 10 * time.Millisecond
	for i, stuck := range []func() error{
		func() error {
			h.Timeout *= 2
			_, err := r.Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
			return err
		},
		func() error { return r.Compile(context.Background(), match+`; function hook(ev) {}`) },
	} {
		// On a busy machine the time may run out before the body reaches the
		// match. It is then stopped, not abandoned, and shows nothing: try again.
		var (
			start time.Time
			err   error
		)
		for range 10 {
			start = time.Now()
			if err = stuck(); bodies.Abandoned() > i {
				break
			}
		}
		if err == nil || !strings.Contains(err.Error(), "ran longer than") {
			t.Errorf("err = %v, want a timeout", err)
		}
		if took := time.Since(start); took > 8*time.Second && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
			t.Errorf("left after %s, want about 2s after the timeout", took)
		}
		if n := bodies.Abandoned(); n != i+1 {
			t.Errorf("%d abandoned bodies counted, want %d", n, i+1)
		}
	}
}

// A declined question reads as null; one that timed out throws, so a body
// that does not catch it fails and the fail mode decides.
func TestRunner_ADeclinedAskIsNullAndATimedOutAskThrows(t *testing.T) {
	declined := &fakeInterruption{answer: func(int, string) tools.Result {
		return tools.Result{Text: `{"declined":true,"interrupt_id":"int_1"}`}
	}}
	h := codeHook(`function hook(ev) { var a = Interruption.ask({question: "q"}); return {decision: a === null ? "allow" : "deny"}; }`)
	got, err := New(declined, nil).Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
	if err != nil || got.Decision != "allow" {
		t.Fatalf("declined: got %+v, %v", got, err)
	}
	timedOut := &fakeInterruption{answer: func(int, string) tools.Result {
		return tools.Result{IsError: true, Text: "interruption timed_out (id=int_1)"}
	}}
	_, err = New(timedOut, nil).Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
	if err == nil || !strings.Contains(err.Error(), "timed_out") {
		t.Fatalf("timed out: err = %v", err)
	}
}

// Interruption is the only tool a body has; reaching for another one fails
// at the call and says why.
func TestRunner_ACallToAnyOtherToolFails(t *testing.T) {
	h := codeHook(`function hook(ev) { Bash({command: "id"}); return {}; }`)
	_, err := New(nil, nil).Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
	if err == nil || !strings.Contains(err.Error(), "only tool is Interruption") {
		t.Fatalf("err = %v", err)
	}
}

// No state crosses from one call to the next: every call starts from a fresh
// runtime.
func TestRunner_NoStateCarriesFromOneCallToTheNext(t *testing.T) {
	h := codeHook(`var n = 0; function hook(ev) { n++; return {decision: "deny", reason: "call " + n}; }`)
	r := New(nil, nil)
	for i := 0; i < 2; i++ {
		got, err := r.Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
		if err != nil || got.Reason != "call 1" {
			t.Fatalf("call %d: got %+v, %v", i+1, got, err)
		}
	}
}

// A misspelt field is refused rather than silently ignored.
func TestRunner_AMisspeltDecisionFieldIsRefused(t *testing.T) {
	h := codeHook(`function hook(ev) { return {decison: "deny"}; }`)
	_, err := New(nil, nil).Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
	if err == nil || !strings.Contains(err.Error(), "decison") {
		t.Fatalf("err = %v", err)
	}
}

// Cancelling the run ends the wait for an answer.
func TestRunner_ACancelledRunEndsTheWait(t *testing.T) {
	f := &fakeInterruption{delay: time.Hour, answer: func(int, string) tools.Result { return answered("x") }}
	h := codeHook(`function hook(ev) { Interruption.ask({question: "q"}); return {}; }`)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() { _, err := New(f, nil).Run(ctx, h, "pre_tool_use", preCall("Read", `{}`)); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled run returned a decision")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait outlived the run")
	}
}

// A body that asks without end is stopped.
func TestRunner_ABodyThatAsksWithoutEndIsStopped(t *testing.T) {
	f := &fakeInterruption{answer: func(int, string) tools.Result { return answered("again") }}
	h := codeHook(`function hook(ev) { for (var i = 0; ; i++) { Interruption.ask({question: "q" + i}); } }`)
	_, err := New(f, nil).Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
	if err == nil || !strings.Contains(err.Error(), "Interruption calls") {
		t.Fatalf("err = %v", err)
	}
	if len(f.inputs) != maxAsks {
		t.Errorf("asked %d times, want the cap %d", len(f.inputs), maxAsks)
	}
}

// Registration refuses a body that would fail on its first call.
func TestRunner_CompileRefusesABrokenBody(t *testing.T) {
	r := New(nil, nil)
	for name, src := range map[string]string{
		"syntax":         `function hook(ev) { return {`,
		"no hook":        `function run(input) { return {}; }`,
		"top-level ask":  `Interruption.ask({question: "q"}); function hook(ev) {}`,
		"top-level loop": `while (true) {}`,
	} {
		if err := r.Compile(context.Background(), src); err == nil {
			t.Errorf("%s: compiled", name)
		}
	}
	if err := r.Compile(context.Background(), `function hook(ev) { return {decision: "allow"}; }`); err != nil {
		t.Errorf("a good body was refused: %v", err)
	}
}

// An observe-only hook reports on something that already happened: it may
// notify, but an ask is refused rather than left waiting on a finished run.
func TestRunner_AnObserveHookMayNotifyButNotAsk(t *testing.T) {
	f := &fakeInterruption{answer: func(int, string) tools.Result { return tools.Result{Text: `{}`} }}
	ctx := hooks.WithObserve(context.Background())
	notify := &hooks.Hook{ID: "h", Owner: "ops", Name: "n", Phase: hooks.PhaseRunEnd, Timeout: time.Second,
		Code: `function hook(ev) { Interruption.notify({message: "run " + ev.run_id + " " + ev.status}); }`}
	if _, err := New(f, nil).Run(ctx, notify, "run_end", hooks.LifecycleHookCall{RunContext: hooks.RunContext{RunID: "r1"}, Status: "failed"}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if len(f.inputs) != 1 || !strings.Contains(f.inputs[0], `"message":"run r1 failed"`) {
		t.Errorf("notify calls = %v", f.inputs)
	}
	ask := &hooks.Hook{ID: "h", Owner: "ops", Name: "a", Phase: hooks.PhaseRunEnd, Timeout: time.Second,
		Code: `function hook(ev) { Interruption.ask({question: "?"}); }`}
	if _, err := New(f, nil).Run(ctx, ask, "run_end", hooks.LifecycleHookCall{}); err == nil || !strings.Contains(err.Error(), "not available to a run_end hook") {
		t.Fatalf("ask: err = %v", err)
	}
	if len(f.inputs) != 1 {
		t.Errorf("the ask reached Interruption: %v", f.inputs)
	}
}

// A body registration refuses is never cached, nor is any body only compiled;
// the run-time cache is bounded; and an oversized body is refused before it is
// parsed. The cache used to keep every body it ever saw, registration's
// included, forever, and a 10 MB body was parsed before the size check.
func TestRunner_TheProgramCacheHoldsOnlyRunBodiesAndIsBounded(t *testing.T) {
	r := New(nil, nil)
	for i := 0; i < 10; i++ {
		_ = r.Compile(context.Background(), fmt.Sprintf("function hook(ev) { return %d; }", i))
		_ = r.Compile(context.Background(), fmt.Sprintf("function run() { return %d; }", i)) // refused: no hook(ev)
	}
	if n := r.lru.Len(); n != 0 {
		t.Errorf("after compiling only, %d programs are cached", n)
	}
	for i := 0; i < maxCachedPrograms+20; i++ {
		if _, err := r.Run(context.Background(), codeHook(fmt.Sprintf("function hook(ev) { var n = %d; }", i)), "pre_tool_use", preCall("Read", `{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if n, m := r.lru.Len(), len(r.cache); n != maxCachedPrograms || m != maxCachedPrograms {
		t.Errorf("cache holds %d (index %d) programs, want the %d most recently run", n, m, maxCachedPrograms)
	}

	big := "function hook(ev) {" + strings.Repeat(" ", hooks.MaxCodeBytes) + "(" // a syntax error, too
	if err := r.Compile(context.Background(), big); err == nil || !strings.Contains(err.Error(), "the limit is") {
		t.Errorf("an oversized body: err = %v, want the size refusal before any parse", err)
	}
}

// A code hook cannot allocate a huge string, array or buffer in one native
// call, which the time budget cannot interrupt — not in hook(ev), and not at
// the top level, which registration evaluates in the request handler. At the
// bounds the same calls work. The probes stay just past each bound, so the
// unfixed runtime allocates only a few MiB when it lets them through.
func TestRunner_OneCallAllocatorsAreBounded(t *testing.T) {
	r := New(nil, nil)
	over := map[string]string{
		"repeat":           `"x".repeat(1048577)`,
		"repeat, longer":   `"ab".repeat(524289)`,
		"padStart":         `"x".padStart(1048577)`,
		"padEnd":           `"x".padEnd(1048577, "y")`,
		"new Array":        `new Array(65537)`,
		"Array()":          `Array(65537)`,
		"[].constructor":   `[].constructor(65537)`,
		"Array.from":       `Array.from({length: 65537})`,
		"a grown join":     `(function () { var a = []; a.length = 65537; return a.join("x"); })()`,
		"a grown fill":     `(function () { var a = []; a.length = 65537; return a.fill(0); })()`,
		"ArrayBuffer":      `new ArrayBuffer(1048577)`,
		"Uint8Array":       `new Uint8Array(1048577)`,
		"Float64Array":     `new Float64Array(131073)`,
		"Uint8Array.from":  `Uint8Array.from({length: 1048577})`,
		"a typed ctor ref": `new (new Uint8Array(1).constructor)(1048577)`,
	}
	for name, expr := range over {
		_, err := r.Run(context.Background(), codeHook("function hook(ev) { var v = "+expr+"; return {}; }"), "pre_tool_use", preCall("Read", `{}`))
		if err == nil || !strings.Contains(err.Error(), "exceeds a code hook's limit") {
			t.Errorf("%s in hook(ev): err = %v, want the limit", name, err)
		}
	}
	if err := r.Compile(context.Background(), `var s = "x".repeat(1048577); function hook(ev) {}`); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("at the top level: err = %v, want the limit", err)
	}

	at := `function hook(ev) {
		var ok = "x".repeat(1048576).length === 1048576 && "x".padEnd(1048576).length === 1048576 &&
			new Array(65536).length === 65536 && Array.from({length: 3}).length === 3 &&
			[1, 2, 3].join("-") === "1-2-3" && String([1, 2]) === "1,2" && [1, 2] instanceof Array &&
			Array.isArray([]) && new Uint8Array(1048576).length === 1048576 && new Uint8Array([1, 2])[1] === 2 &&
			new Uint8Array(new ArrayBuffer(8)).length === 8 && Uint8Array.BYTES_PER_ELEMENT === 1;
		return ok ? {} : {decision: "deny", reason: "an in-bounds call misbehaved"};
	}`
	// The in-bounds calls build MiB-sized values; under -race on a loaded CI
	// runner that can pass the default 1s budget, which this case does not
	// test, so it runs with room to finish.
	roomy := codeHook(at)
	roomy.Timeout = 30 * time.Second
	if d, err := r.Run(context.Background(), roomy, "pre_tool_use", preCall("Read", `{}`)); err != nil || d.Decision != "" {
		t.Errorf("at the bounds: %+v, %v", d, err)
	}
}

// Registration parses the body and runs its top level, so a body that nests or
// recurses without end must fail there and not end the process.
func TestCompile_RefusesDeepNestingAndRunawayRecursion(t *testing.T) {
	r := New(nil, nil)
	for name, tc := range map[string]struct{ src, want string }{
		"nesting":     {strings.Repeat("[", 250_000), "opening brackets"},
		"arrows":      {strings.Repeat("a=>", 60_000) + "1", "levels deep"},
		"constructor": {`(function () {}).constructor("[")`, "EvalError"},
	} {
		if err := r.Compile(context.Background(), tc.src); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one that says %q", name, err, tc.want)
		}
	}
	const recurse = `function f() { return JSON.stringify({toJSON: f}); }`
	if err := r.Compile(context.Background(), recurse+` f(); function hook(ev) {}`); err == nil {
		t.Error("a top level that recurses without end was registered")
	}
}

// Reading the decision runs the body's code too: a fault there is the hook's
// error, not a panic in the run that called it.
func TestRunner_AFaultWhileReadingTheDecisionFailsTheHook(t *testing.T) {
	for body, want := range map[string]string{
		`function hook(ev) { return {get decision() { throw new Error("no") }} }`:                "the hook threw: Error: no",
		`function hook(ev) { return {get decision() { for (;;) {} }} }`:                          "timeout",
		`function hook(ev) { return {decision: {get a() { throw 1 }}} }`:                         "the hook threw: 1",
		`function hook(ev) { throw {toString() { throw 1 }} }`:                                   "cannot be shown as text",
		`var n = 0; Object.defineProperty(globalThis, "hook", {get() { throw new Error("g") }})`: "the hook threw: Error: g",
	} {
		h := codeHook(body)
		h.Timeout = 200 * time.Millisecond
		_, err := New(nil, nil).Run(context.Background(), h, "pre_tool_use", preCall("Read", `{}`))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s\nerr = %v, want %q", body, err, want)
		}
	}
	if err := New(nil, nil).Compile(context.Background(), `Object.defineProperty(globalThis, "hook", {get() { throw new Error("g") }})`); err == nil {
		t.Error("a body whose hook cannot be read was registered")
	}
}

// abandon leaves n bodies of tenant running in p until the test ends.
func abandon(t *testing.T, p *codeslots.Pool, tenant string, n int) {
	t.Helper()
	release, interrupted := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	close(interrupted)
	var wg sync.WaitGroup
	for range n {
		slot, err := p.Acquire(context.Background(), tenant, 0)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() { _ = slot.Run(context.Background(), "test", interrupted, func() { <-release }) })
	}
	wg.Wait()
}

// Whoever makes bodies run on must not switch off a hook that guards a tool,
// nor touch another tenant's.
func TestRunner_ATenantAtItsLimitIsDeniedAndNoOtherIs(t *testing.T) {
	slots := &codeslots.Set{Hooks: codeslots.NewPool("hook", 2, 8)}
	r := New(nil, slots)
	abandon(t, slots.Hooks, "a", 2)
	h := codeHook(`function hook(ev) { return {decision: "allow"}; }`)
	h.Phase, h.FailMode, h.Timeout = hooks.PhasePre, hooks.FailOpen, 10*time.Second
	set := hooks.NewSet()
	if _, err := set.Register(h); err != nil {
		t.Fatal(err)
	}
	d := hooks.NewDispatcher(set, nil)
	d.SetCodeRunner(r)
	pre := func(tenant string) hooks.PreOutcome {
		ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: tenant})
		return d.RunPre(ctx, hooks.Identity{Agent: "x", Tenant: tenant}, hooks.ToolCall{ID: "1", Name: "Read", Input: json.RawMessage(`{}`)})
	}
	if out := pre("a"); out.Deny == nil {
		t.Errorf("tenant a's call went ahead without its hook: %+v", out)
	} else if len(out.Decisions) != 1 || out.Decisions[0].FailMode != hooks.FailClosed {
		t.Errorf("decisions = %+v, want one that failed closed", out.Decisions)
	}
	if out := pre("b"); out.Deny != nil || len(out.Decisions) != 0 {
		t.Errorf("tenant b's hook did not run: %+v", out)
	}
}

func TestRunner_RegistrationHasSlotsOfItsOwn(t *testing.T) {
	slots := &codeslots.Set{Hooks: codeslots.NewPool("hook", 1, 8), Definitions: codeslots.NewPool("definition", 1, 8)}
	r := New(nil, slots)
	abandon(t, slots.Definitions, "a", 1)
	reg := func(tenant, code string) error {
		return r.Compile(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: tenant}), code)
	}
	// Without a slot the body is not even parsed: this one would not.
	if err := reg("a", `function hook( {`); !errors.Is(err, codeslots.ErrNoSlot) {
		t.Errorf("err = %v, want %v", err, codeslots.ErrNoSlot)
	}
	if err := reg("b", `function hook( {`); err == nil || !strings.Contains(err.Error(), "syntax error") {
		t.Errorf("err = %v, want the syntax error", err)
	}
	if err := reg("b", `function hook(ev) {}`); err != nil {
		t.Errorf("tenant b: %v", err)
	}
	if _, err := r.Run(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "a"}), codeHook(`function hook(ev) {}`), "pre_tool_use", preCall("Read", `{}`)); err != nil {
		t.Errorf("tenant a's hook call: %v", err)
	}
}

// A hook's first call compiles its body, inside the slot of the call.
func TestRunner_ACallCompilesInItsSlot(t *testing.T) {
	slots := &codeslots.Set{Hooks: codeslots.NewPool("hook", 1, 8)}
	r := New(nil, slots)
	abandon(t, slots.Hooks, "a", 1)
	h := codeHook(`function hook( {`)
	call := func(tenant string) error {
		_, err := r.Run(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: tenant}), h, "pre_tool_use", preCall("Read", `{}`))
		return err
	}
	if err := call("a"); !errors.Is(err, hooks.ErrNotRun) {
		t.Errorf("err = %v, want no slot", err)
	}
	// A stored body that does not compile is the hook's own failure, so its fail
	// mode decides.
	if err := call("b"); err == nil || errors.Is(err, hooks.ErrNotRun) || !strings.Contains(err.Error(), "syntax error") {
		t.Errorf("err = %v, want the syntax error", err)
	}
	if n := slots.Hooks.Running(); n != 1 {
		t.Errorf("%d slots taken, want the abandoned body's", n)
	}
}
