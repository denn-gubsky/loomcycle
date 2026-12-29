package codejs

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"runtime/debug"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"go.opentelemetry.io/otel/trace"

	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/codeslots"
)

// providerID is the stable wire identity of the synthetic code provider.
const providerID = "code-js"

// syntheticModel is the model string reported on usage/OTEL for every
// code-agent run (RFC J Decision 9). Token counters are always zero.
const syntheticModel = "loomcycle/code-js"

// DefaultRunTimeout is a code-js run's budget of ACTIVE time (time spent
// waiting does not count), enforced by interrupting the replay turn that
// crosses it, when neither the run, its agent nor the operator
// (providers.code-js.options.run_timeout_seconds) sets one.
const DefaultRunTimeout = 120 * time.Second

// DefaultMaxWall is how long a code-js run may LIVE, waits included, when the
// operator sets no providers.code-js.options.max_wall_seconds. The run budget
// excludes waits, so without this a run that only waits never ends. A day is
// far past any legitimate orchestration — a fan-out of model-driven children
// takes minutes to hours — yet still ends a runaway the same day, freeing its
// goroutine, its admission slot and whatever its children spend.
const DefaultMaxWall = 24 * time.Hour

// maxCallStack bounds how deep an agent body's functions call each other. A call
// that goes through native code (a toJSON method, a map callback, a getter)
// uses the goroutine's stack, and outgrowing that ends the process, not the
// run. The limit leaves each call 256 KiB of the 512 MiB a goroutine can use;
// one such call takes about 2 KiB. Hooks get 512; an agent body may walk a list
// or a tree of its data with a recursive function, and plain calls between
// JavaScript functions use no goroutine stack at all.
//
// It is not a bound on the stack. goja does not count the levels native code
// goes down by itself: JSON.stringify of a deep value, a long prototype chain,
// a native function that calls itself.
const maxCallStack = 2_000

// fixedEpochMs / fixedSeed pin the clock + RNG across ALL runs under
// providers.code-js.options.deterministic: true (cross-run reproducibility for
// testing / snapshot equality). 2023-11-14T22:13:20Z.
const (
	fixedEpochMs int64  = 1700000000000
	fixedSeed    uint32 = 0x9e3779b9
)

// Config is the provider's construction-time configuration: the code root
// from LOOMCYCLE_CODE_AGENTS_ROOT, the rest from providers.code-js.options.
type Config struct {
	CodeRoot      string // resolved $LOOMCYCLE_CODE_AGENTS_ROOT (default ./agent_code)
	Deterministic bool   // providers.code-js.options.deterministic (cross-run reproducibility)
	RunTimeout    time.Duration
	MaxWall       time.Duration // a run's lifetime limit, waits included; 0 → DefaultMaxWall
	Logger        *slog.Logger  // nil → discarded
	// Bodies limits the turns that run at once. A server gives every provider
	// the same pool; nil makes one for this provider alone.
	Bodies *codeslots.Pool
}

// Provider is the RFC J synthetic code-js Provider, Appendix-B replay model.
// One instance is shared by every code-agent; it resolves each agent's JS from
// the RunMeta agent name on ctx. It is STATELESS across Call invocations: each
// Call builds a fresh runtime, replays the run's recorded tool results from
// the transcript, and stops at the first un-recorded call. No continuation, no
// registry, no parked goroutine.
type Provider struct {
	compiler      *compiler
	deterministic bool
	runTimeout    time.Duration
	maxWall       time.Duration
	logger        *slog.Logger
	// id is the provider identity reported by ID(). Defaults to providerID
	// ("code-js") in New(); the RFC BF driver registry sets it from
	// DriverOptions.ID.
	id string
	// capsPatch is an optional operator override applied inside Capabilities()
	// (RFC BF). Nil = advertise the driver defaults.
	capsPatch *providers.CapabilityPatch

	counter atomic.Uint64 // mints unique tool_use IDs for the transcript
	bodies  *codeslots.Pool
	// maxStretch is the constant of that name, shorter in a test.
	maxStretch time.Duration
}

// New builds the provider. RunTimeout falls back to DefaultRunTimeout and
// MaxWall to DefaultMaxWall: there is no "unlimited" wall limit, only a large
// one an operator sets on purpose.
func New(cfg Config) *Provider {
	if cfg.RunTimeout <= 0 {
		cfg.RunTimeout = DefaultRunTimeout
	}
	if cfg.MaxWall <= 0 {
		cfg.MaxWall = DefaultMaxWall
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	bodies := cfg.Bodies
	if bodies == nil {
		bodies = codeslots.New().Agents
	}
	return &Provider{
		compiler:      newCompiler(cfg.CodeRoot),
		deterministic: cfg.Deterministic,
		runTimeout:    cfg.RunTimeout,
		maxWall:       cfg.MaxWall,
		logger:        logger,
		id:            providerID,
		bodies:        bodies,
		maxStretch:    maxStretch,
	}
}

func (p *Provider) ID() string { return p.id }

// Capabilities: code-js streams events but has no LLM-shaped knobs — no native
// cache, no parallel tool calls (one frontier at a time), no thinking/effort.
func (p *Provider) Capabilities() providers.Capabilities {
	// UnboundedIterations: a code-agent's run() makes an arbitrary number of
	// SEQUENTIAL tool calls, each a loop turn; the MaxIterations soft-cap is
	// unusable here. The run is bounded by its run-level budget of active time
	// (see Call/interruptWatch), not by an iteration count — and, since that
	// budget excludes waits, by RunWallLimit, which the loop enforces on the
	// run's whole lifetime.
	// MetadataViaInput: code-js receives run metadata structurally as
	// input.metadata / input.payload_metadata (see buildInput), so the
	// run-build path must not also serialize it into prompt segments.
	return p.capsPatch.Apply(providers.Capabilities{Streaming: true, UnboundedIterations: true, RunWallLimit: p.maxWall, MetadataViaInput: true})
}

// Probe always succeeds — code-js is in-process, always reachable.
func (p *Provider) Probe(ctx context.Context) error { return nil }

// ListModels returns empty (not nil): code-js is reachable, but its "models"
// are agent JS files resolved at run time, not a fixed enumerable list.
func (p *Provider) ListModels(ctx context.Context) ([]string, error) {
	return []string{}, nil
}

// Compile validates that an agent's index.js exists and parses, returning its
// content hash. Called by the AgentDef loader at load time so a broken
// code-agent fails the load (not the first fire) and the hash is available for
// AgentDef lineage / the provider.code_hash OTEL attribute.
func (p *Provider) Compile(agentName string) (hash string, err error) {
	c, err := p.compiler.load(agentName)
	if err != nil {
		return "", err
	}
	return c.hash, nil
}

// Call runs the agent's JS for one turn and streams events. A code-agent run
// is a SEQUENCE of Call invocations driven by the loop: each Call replays the
// tool results recorded in req.Messages (fast-forward, no dispatch), then —
//   - reaches an un-recorded tool call → emits EventToolCall + StopReason
//     "tool_use"; the loop dispatches and re-invokes Call with the result
//     appended, advancing the frontier by one.
//   - run() returns → emits the final text + EventDone "end_turn".
//   - run() throws → EventError, kind code_agent_threw.
//
// The runtime is built and discarded WITHIN this Call — nothing is held across
// the loop's dispatch gap. The provider never imports internal/tools and never
// dispatches a tool itself.
func (p *Provider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	out := make(chan providers.Event)

	meta, _ := providers.RunMetaFromContext(ctx)
	// Inline body (substrate code_body, RFC J) wins over the filesystem
	// fallback — the symmetry that lets a code agent run with no host FS
	// bind. Empty body ⇒ agent_code/<name>/index.js as before.
	src, err := p.compiler.find(meta.AgentName, meta.CodeBody)
	if err != nil {
		go emitErr(out, "code_agent_load: "+err.Error())
		return out, nil
	}
	seed, anchorMs := p.determinism(meta)
	// budget bounds THIS turn — but it is the WHOLE RUN's remaining budget, not
	// a fresh per-turn timeout, so the sum across all replay turns can never
	// exceed it. This is what lets the loop exempt code-js from the
	// MaxIterations cap (Capabilities().UnboundedIterations) and rely on the
	// budget as the sole bound.
	//
	// The budget is ACTIVE time: the run's clock (stamped by the loop) stops
	// while the run waits — on sub-agents, a team walk, a channel, an answer —
	// so an orchestrator blocked on its children is parked, not timing out
	// under them. A busy JavaScript loop or a slow non-waiting tool call still
	// counts. Without a clock (direct, non-loop callers / tests) the budget runs
	// from RunMeta.StartedAt, and without that it is a flat per-turn budget.
	//
	// A per-run / per-agent run_timeout_seconds override (resolved server-side,
	// carried on RunMeta) wins over the global
	// providers.code-js.options.run_timeout_seconds default.
	total := p.runTimeout
	if meta.RunTimeoutSeconds > 0 {
		total = time.Duration(meta.RunTimeoutSeconds) * time.Second
	}
	clock := providers.RunClockFromContext(ctx)
	budget := total
	switch {
	case clock != nil:
		clock.SetBudget(total)
		budget = total - clock.State().Active
	case !meta.StartedAt.IsZero():
		budget = time.Until(meta.StartedAt.Add(total))
	}
	// Emit a loomcycle.provider.call span for parity with the real LLM drivers
	// (which each open one). The synthetic provider makes no HTTP request, so
	// this is the canonical place to attach provider.code_hash (RFC J Decision
	// 9) — operators can answer "which index.js version produced this run" and
	// filter synthetic-code runs via provider.kind. Span is ended in runTurn.
	spanCtx, span := lcotel.RecordProviderCall(ctx, lcotel.ProviderCallAttrs{
		Provider: providerID,
		Model:    syntheticModel,
		Kind:     "synthetic-code",
		CodeHash: src.hash,
	})
	go p.runTurn(spanCtx, out, span, meta, src, buildInput(req, meta), extractRecorded(req), toolNames(req), seed, anchorMs, budget, total, clock)
	return out, nil
}

// runTurn executes one replay turn on its own (short-lived) goroutine: build
// runtime → harden + hook → bind → run() → emit the turn's outcome → close.
// The goroutine lives only for the JS execution (µs–ms), never across a
// dispatch gap. The JavaScript itself runs on a second goroutine: one that does
// not stop when interrupted is abandoned, so the turn still ends and the run
// frees its slot. clock is the run's (nil without one), read only to report
// the time spent waiting when the budget runs out.
func (p *Provider) runTurn(ctx context.Context, out chan providers.Event, span trace.Span, meta providers.RunMeta, src *source, input map[string]any, recorded []toolRecord, allowed []string, seed uint32, anchorMs int64, budget, total time.Duration, clock *providers.RunClock) {
	defer close(out)
	defer span.End()
	defer func() {
		// The body's own faults are errors (Guard). A panic here is a fault of
		// the engine or of this package, and must not end the process.
		if r := recover(); r != nil {
			p.logger.ErrorContext(ctx, "code-js turn panicked; recovered", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			out <- errorEvent("code_agent_threw: the JavaScript engine failed on this code")
		}
	}()

	// A run already past its budget — a slow tool call, which counts, spent
	// the rest of it — fails here rather than racing a turn that may finish
	// before any timer can fire.
	if budget <= 0 {
		out <- errorEvent(timeoutMessage(total, clock))
		return
	}

	// The slot comes before anything that takes much time or memory: compiling
	// the body, which can take a second and more and cannot be interrupted, and
	// running it. The wait for it spends the budget: the run's clock does not stop.
	asked := time.Now()
	slot, err := p.bodies.Acquire(ctx, meta.TenantID, budget)
	if err != nil {
		msg := "code_agent_refused: " + err.Error()
		if !errors.Is(err, codeslots.ErrNoSlot) {
			msg = stopMessage(ctx, causeCancel, total, clock)
		}
		out <- errorEvent(msg)
		return
	}
	defer slot.Close()
	budget -= time.Since(asked)

	rt := goja.New()
	rt.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))
	hardenSandbox(rt, seed, anchorMs)
	InstallLimits(rt, agentLimitsProgram)
	rt.SetMaxCallStackSize(maxCallStack)

	state := &replayState{rt: rt, recorded: recorded, begun: time.Now()}
	buildBindFunc(allowed)(rt, state.emit)

	// Interrupt the runtime on ctx cancel / per-turn timeout. A replay turn is
	// short, but a CPU-bound JS loop (while(true){}) executes bytecode and so
	// is interruptible. Stopped as soon as the turn finishes.
	stop := make(chan struct{})
	defer close(stop)
	interrupted := make(chan struct{})
	go p.interruptWatch(ctx, state, stop, interrupted, budget)

	// An abandoned body still writes its result, at any time later, so events is
	// another variable.
	var result []providers.Event
	err = slot.Run(ctx, "agent "+meta.AgentName, interrupted, func() {
		result = p.evaluate(ctx, state, src, input, total, clock)
	})
	var events []providers.Event
	switch {
	case errors.Is(err, codeslots.ErrAbandoned):
		// state still belongs to the body, except the cause, which is atomic.
		events = []providers.Event{errorEvent(stopMessage(ctx, state.interruptCause(), total, clock))}
	case err != nil:
		events = []providers.Event{errorEvent("code_agent_threw: " + err.Error())}
	default:
		events = result
	}
	for _, ev := range events {
		out <- ev
	}
}

// evaluate compiles the body when it is new, runs it for one turn and returns
// the turn's events.
func (p *Provider) evaluate(ctx context.Context, state *replayState, src *source, input map[string]any, total time.Duration, clock *providers.RunClock) []providers.Event {
	code, err := p.compiler.compile(src)
	if err != nil {
		return []providers.Event{errorEvent("code_agent_load: " + err.Error())}
	}
	rt := state.rt
	var runFn goja.Callable
	err = Guard(rt, func() error {
		_, err := rt.RunProgram(code.prog)
		if err == nil {
			runFn, _ = goja.AssertFunction(rt.Get("run"))
		}
		return err
	})
	if err != nil {
		return []providers.Event{errorEvent(p.classifyRunErr(state, ctx, state.interruptCause(), err, "evaluating index.js", total, clock))}
	}
	if runFn == nil {
		return []providers.Event{errorEvent("code_agent_threw: index.js defines no top-level run(input) function")}
	}

	var final string
	err = Guard(rt, func() error {
		ret, err := runFn(goja.Undefined(), stableJSValue(rt, input))
		if err == nil {
			final = extractFinalText(rt, ret)
		}
		return err
	})
	if err != nil {
		// A frontier, divergence, or watcher (timeout/cancel) Interrupt surfaces
		// here as the error. A watcher interrupt takes PRECEDENCE over a frontier
		// reached in the same instant: otherwise a run that overran its budget
		// while reaching its next tool call would dispatch that call (a full
		// child run for a fan-out orchestrator) past the deadline and report a
		// normal tool_use, masking the timeout. cause is causeNone unless the
		// watcher fired, so the normal frontier path is unchanged.
		cause := state.interruptCause()
		if cause == causeNone && state.frontier != nil {
			fr := state.frontier
			id := fmt.Sprintf("cj-%d-%d", p.counter.Add(1), fr.idx)
			return []providers.Event{
				{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: fr.name, Input: fr.input}},
				{Type: providers.EventDone, StopReason: "tool_use", Usage: zeroUsage()},
			}
		}
		return []providers.Event{errorEvent(p.classifyRunErr(state, ctx, cause, err, "run", total, clock))}
	}

	var events []providers.Event
	if final != "" {
		events = append(events, providers.Event{Type: providers.EventText, Text: final})
	}
	return append(events, providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: zeroUsage()})
}

// classifyRunErr maps a non-frontier run() error to a code-agent error string.
// cause is interruptWatch's authoritative stop reason (causeNone unless the
// watcher interrupted the runtime); total is the effective configured budget
// (per-run/per-agent override or the global default), surfaced in the timeout
// message with the time the run's clock (nil without one) spent waiting.
// Divergence is checked first because it is a determinism bug the operator
// must fix and is more actionable than "it timed out"; the watcher cause is
// preferred over ctx.Err() so a budget timeout that coincides with a parent
// cancel is not misreported as a cancellation.
func (p *Provider) classifyRunErr(state *replayState, ctx context.Context, cause interruptCause, err error, where string, total time.Duration, clock *providers.RunClock) string {
	switch {
	case state.diverged != nil:
		d := state.diverged
		return fmt.Sprintf("code_agent_replay_divergence: tool call #%d was %q on a prior turn but %q on replay — non-deterministic control flow or serialization. Common causes: an unhooked clock/RNG source (try providers.code-js.options.deterministic: true), OR serializing an object with non-deterministic key/iteration order into a tool input (loomcycle sorts input.metadata keys, but normalize any OTHER object to a fixed key order before JSON.stringify — DETERMINISTIC=1 does NOT fix key-order divergence)", d.idx, d.expected, d.got)
	case cause != causeNone:
		return stopMessage(ctx, cause, total, clock)
	case IsStackOverflow(err):
		return fmt.Sprintf("code_agent_threw: %s: functions call each other more than %d deep", where, maxCallStack)
	default:
		return fmt.Sprintf("code_agent_threw: %s: %s", where, err)
	}
}

// stopMessage is the error of a turn interruptWatch stopped.
func stopMessage(ctx context.Context, cause interruptCause, total time.Duration, clock *providers.RunClock) string {
	switch cause {
	case causeCancel:
		// Parent/operator cancellation (the ctx.Done branch of interruptWatch).
		// ctx.Err() is non-nil here since that branch only fires after ctx.Done.
		msg := "canceled"
		if e := ctx.Err(); e != nil {
			msg = e.Error()
		}
		return "code_agent_cancelled: " + msg
	case causeStretchLimit:
		return fmt.Sprintf("code_agent_timeout: the code ran for %s without a tool call; that is the most it may, whatever the run's budget", maxStretch)
	default:
		// Whole-run budget elapsed (the timer branch of interruptWatch). This
		// is NOT a throw at some line — the replay was merely interrupted there —
		// so attribute no source line.
		return timeoutMessage(total, clock)
	}
}

// timeoutMessage is the code_agent_timeout error. The budget counts only
// ACTIVE time; the message says so, and how long the run waited besides, so
// an operator does not raise the budget to cover waits that never counted.
func timeoutMessage(total time.Duration, clock *providers.RunClock) string {
	waited := ""
	if clock != nil {
		waited = fmt.Sprintf("; it also waited %s, which did not count", clock.State().Waited.Round(time.Millisecond))
	}
	return fmt.Sprintf("code_agent_timeout: run used up its %s budget of active time (time spent waiting on sub-agents, team runs, channels or answers does not count%s; raise run_timeout_seconds per-agent / per-run, or providers.code-js.options.run_timeout_seconds globally)", total, waited)
}

// interruptWatch Interrupts the runtime if the turn's ctx is cancelled or
// the remaining run budget elapses, then exits when the turn finishes (stop
// closed). budget is the WHOLE RUN's remaining active time (see Call), so
// the last turn to cross it is interrupted — the run's active total can't
// exceed its budget even with the loop's iteration cap disabled. budget is
// positive: runTurn fails a turn that starts with none left. No wait happens
// inside a turn (tool calls are dispatched between turns), so a plain timer
// over the turn is exact. It also ends a turn that runs for maxStretch
// without a tool call. interrupted is closed once the runtime has been told
// to stop.
func (p *Provider) interruptWatch(ctx context.Context, state *replayState, stop <-chan struct{}, interrupted chan<- struct{}, budget time.Duration) {
	// Record the cause BEFORE the interrupt, so the runtime goroutine sees it
	// the instant run() returns the interrupt error: a budget timeout is then
	// never misreported as a cancel, as a throw at whatever line the replay was
	// interrupted, or as a tool_use reached in the same instant.
	interrupt := func(cause interruptCause, why error) {
		state.cause.Store(int32(cause))
		state.rt.Interrupt(why)
		close(interrupted)
	}
	end := time.NewTimer(budget)
	defer end.Stop()
	stretch := time.NewTimer(p.maxStretch)
	defer stretch.Stop()
	for {
		select {
		case <-ctx.Done():
			interrupt(causeCancel, ctx.Err())
			return
		case <-end.C:
			interrupt(causeTimeout, context.DeadlineExceeded)
			return
		case <-stretch.C:
			if left := p.maxStretch - state.sinceLastCall(); left > 0 {
				stretch.Reset(left)
				continue
			}
			interrupt(causeStretchLimit, context.DeadlineExceeded)
			return
		case <-stop:
			return
		}
	}
}

// determinism returns the (seed, anchorMs) for a run. Always-on within-run
// determinism: seed from the run id, anchor from the run start. Under the
// deterministic flag, both are fixed across all runs (cross-run reproducible).
func (p *Provider) determinism(meta providers.RunMeta) (uint32, int64) {
	if p.deterministic {
		return fixedSeed, fixedEpochMs
	}
	seed := fixedSeed
	if meta.RunID != "" || meta.AgentName != "" {
		seed = hash32(meta.RunID + "|" + meta.AgentName)
	}
	anchor := fixedEpochMs
	if !meta.StartedAt.IsZero() {
		anchor = meta.StartedAt.UnixMilli()
	}
	return seed, anchor
}

func hash32(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// buildInput assembles the JS run(input) argument: the latest user prompt text,
// a trusted `metadata` object, an untrusted `payload_metadata` object, the
// run's untrusted blocks as an `untrusted` array, and the run's trusted text
// alone as `trusted_prompt` (taken from RunMeta, which the loop builds from the
// typed segments — never from the fenced prompt text here).
// Credentials are deliberately absent (RFC F) — the JS never sees bearer values.
//
// untrusted is ALWAYS an array, so a script reads .length without a guard. It
// is built as []any of map[string]any on purpose: that is the shape
// stableJSValue walks, which is what keeps it byte-identical across replays.
//
// metadata starts from the caller's trusted RunMeta.Metadata, then the
// reserved keys user_id/agent are written LAST so a caller-supplied blob can
// never shadow the loop-stamped identity. payload_metadata carries the
// external-trigger-body projection verbatim (the JS author treats it as
// untrusted input).
func buildInput(req providers.Request, meta providers.RunMeta) map[string]any {
	md := map[string]any{}
	for k, v := range meta.Metadata {
		md[k] = v
	}
	md["user_id"] = meta.UserID
	md["agent"] = meta.AgentName
	untrusted := make([]any, len(meta.Untrusted))
	for i, u := range meta.Untrusted {
		untrusted[i] = map[string]any{"kind": u.Kind, "text": u.Text}
	}
	out := map[string]any{
		"prompt":         latestUserText(req),
		"trusted_prompt": meta.TrustedPrompt,
		"metadata":       md,
		"untrusted":      untrusted,
	}
	if len(meta.PayloadMetadata) > 0 {
		out["payload_metadata"] = meta.PayloadMetadata
	}
	return out
}

// stableJSValue converts a Go value into a goja value with DETERMINISTIC key
// order: every map is materialized as a JS object whose properties are inserted
// in sorted-key order. This is load-bearing for the replay model. The input
// tree carries caller metadata as Go map[string]any (decoded from JSON, where
// original key order is already lost); goja's default rt.ToValue iterates a Go
// map in Go's randomized iteration order, so the SAME metadata produced a JS
// object with a DIFFERENT key order on each Call/runtime build. An agent that
// JSON.stringify(s) input.metadata into a tool_use input then emitted
// byte-different bytes turn-1 vs replay → spurious code_agent_replay_divergence
// (observed in the JobEmber ats-filter-batch orchestrator, 2026-06). Note
// providers.code-js.options.deterministic: true does NOT help — it pins the RNG/clock,
// not Go-map order. Sorting keys here makes input.* byte-stable across turns so
// no chunk-in-JS agent has to normalize its own serialization. Arrays keep
// their order (slices are ordered); only maps are reordered. JS objects are
// insertion-ordered, so sorted insertion yields a sorted, stable iteration.
func stableJSValue(rt *goja.Runtime, v any) goja.Value {
	switch t := v.(type) {
	case map[string]any:
		obj := rt.NewObject()
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			_ = obj.Set(k, stableJSValue(rt, t[k]))
		}
		return obj
	case []any:
		elems := make([]any, len(t))
		for i, e := range t {
			elems[i] = stableJSValue(rt, e)
		}
		return rt.NewArray(elems...)
	default:
		return rt.ToValue(v)
	}
}

// latestUserText concatenates the text blocks of the most recent user-role
// message (the fresh prompt on the first turn).
func latestUserText(req providers.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role != "user" {
			continue
		}
		var sb strings.Builder
		for _, b := range m.Content {
			if b.Type == "text" {
				sb.WriteString(b.Text)
			}
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	return ""
}

// toolNames returns the names of the tools the loop exposed to this run
// (from the agent's tools). The bindings register ONLY these.
func toolNames(req providers.Request) []string {
	names := make([]string, 0, len(req.Tools))
	for _, t := range req.Tools {
		names = append(names, t.Name)
	}
	return names
}

func zeroUsage() *providers.Usage { return &providers.Usage{Model: syntheticModel} }

func errorEvent(msg string) providers.Event {
	return providers.Event{Type: providers.EventError, Error: msg}
}

func emitErr(out chan providers.Event, msg string) {
	out <- providers.Event{Type: providers.EventError, Error: msg}
	close(out)
}

// compile-time assertion that the provider satisfies the interface.
var _ providers.Provider = (*Provider)(nil)
