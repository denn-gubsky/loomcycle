package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// interruptionFixture builds an Interruption tool backed by a
// SQLite store + a real channels.Bus, with a ctx pre-populated with
// a run row + a permissive policy (Enabled=true, kinds=question).
// Tests override individual ctx values where they want to exercise
// specific gates.
func interruptionFixture(t *testing.T) (*Interruption, context.Context, string, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	sess, err := s.CreateSession(ctx, "t", "qa-agent", "alice")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: "a_test",
		UserID:  "alice",
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	tool := &Interruption{
		Store:             s,
		Bus:               channels.NewBus(),
		DefaultTimeout:    0, // no implicit timeout
		MaxTimeout:        time.Minute,
		HeartbeatInterval: 0, // ticker disabled by default in tests (RunID empty would also disable)
	}
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "alice", AgentID: "a_test"})
	ctx = tools.WithRunID(ctx, run.ID)
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Interruption = tools.NewInterruptionPolicyHolder(tools.InterruptionPolicyValue{Enabled: true})
	})
	return tool, ctx, run.ID, func() { _ = s.Close() }
}

// waitPending waits for the run to have a pending interrupt — the ask that
// creates it runs on another goroutine — and returns the pending rows.
func waitPending(t *testing.T, tool *Interruption, ctx context.Context) []store.InterruptRow {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		pending, err := tool.Store.InterruptListByRun(ctx, tools.RunID(ctx), store.InterruptStatusPending)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(pending) > 0 {
			return pending
		}
		if time.Now().After(deadline) {
			t.Fatal("the ask never created its pending interrupt")
		}
	}
}

func TestInterruption_DefaultDeny(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()
	// Strip the permissive policy → default-deny.
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Interruption = tools.NewInterruptionPolicyHolder(tools.InterruptionPolicyValue{Enabled: false})
	})

	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"ask","question":"hi?"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Errorf("expected is_error=true on default-deny, got result: %+v", res)
	}
	if !strings.Contains(res.Text, "not enabled") {
		t.Errorf("expected refusal message; got %q", res.Text)
	}
}

func TestInterruption_AskBlockUntilResolve(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()

	// Kick off ask in a goroutine — it blocks on bus.Wait.
	resCh := make(chan tools.Result, 1)
	go func() {
		res, err := tool.Execute(ctx, json.RawMessage(`{
			"op":"ask",
			"question":"Proceed with delete?",
			"options":["Yes","No"],
			"timeout_ms":5000
		}`))
		if err != nil {
			t.Errorf("Execute: %v", err)
		}
		resCh <- res
	}()

	// Find the pending row + resolve it (simulating the HTTP
	// resolve handler doing the work).
	pending := waitPending(t, tool, ctx)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending interrupt, got %d", len(pending))
	}
	id := pending[0].InterruptID
	if err := tool.Store.InterruptResolve(ctx, id, "Yes", store.InterruptResolvedByWebUI, nil); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	tool.Bus.Notify("intr:" + id)

	select {
	case res := <-resCh:
		if res.IsError {
			t.Fatalf("expected non-error result; got %+v", res)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatalf("result not JSON: %v (raw %q)", err, res.Text)
		}
		if out["answer"] != "Yes" {
			t.Errorf("answer=%v, want Yes", out["answer"])
		}
		if out["resolved_by"] != store.InterruptResolvedByWebUI {
			t.Errorf("resolved_by=%v", out["resolved_by"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ask did not wake after resolve")
	}
}

// TestInterruption_DeclineReturnsNonErrorResult pins RFC BH P2: when the
// operator declines a pending question (InterruptFinish → declined + wake),
// the blocked ask returns a NON-error tool_result telling the agent to
// proceed — distinct from the error-shaped cancelled/timeout results, so the
// loop continues rather than retrying or aborting. The interrupt declares
// options to prove a decline needs no valid answer.
func TestInterruption_DeclineReturnsNonErrorResult(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()

	resCh := make(chan tools.Result, 1)
	go func() {
		res, err := tool.Execute(ctx, json.RawMessage(`{
			"op":"ask",
			"question":"Proceed with delete?",
			"options":["Yes","No"],
			"timeout_ms":5000
		}`))
		if err != nil {
			t.Errorf("Execute: %v", err)
		}
		resCh <- res
	}()

	pending := waitPending(t, tool, ctx)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending interrupt, got %d", len(pending))
	}
	id := pending[0].InterruptID

	// Decline (no answer) — mirrors what the HTTP handler does for the
	// declined disposition: InterruptFinish(declined) + Notify.
	if err := tool.Store.InterruptFinish(ctx, id, store.InterruptStatusDeclined, store.InterruptResolvedByWebUI); err != nil {
		t.Fatalf("InterruptFinish(declined): %v", err)
	}
	tool.Bus.Notify("intr:" + id)

	select {
	case res := <-resCh:
		if res.IsError {
			t.Fatalf("declined result must NOT be is_error (agent should proceed); got %+v", res)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatalf("result not JSON: %v (raw %q)", err, res.Text)
		}
		if out["declined"] != true {
			t.Errorf("declined=%v, want true (raw %q)", out["declined"], res.Text)
		}
		if out["resolved_by"] != store.InterruptResolvedByWebUI {
			t.Errorf("resolved_by=%v, want webui", out["resolved_by"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ask did not wake after decline")
	}
}

// TestInterruption_AskWakesOnCrossRuntimeResolve guards the F15 durable-wake
// backstop. In a multi-full-runtime topology the resolve lands on a DIFFERENT
// runtime: the DB row flips to resolved but THIS process's in-memory Bus is
// never Notified. Without the resolve-poll the ask hangs to its operator
// timeout; with it, the poll detects the terminal row and wakes the Wait.
// (Distinguished from TestInterruption_AskBlockUntilResolve by the deliberate
// absence of a tool.Bus.Notify call.)
func TestInterruption_AskWakesOnCrossRuntimeResolve(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()

	// Tight poll so the test doesn't wait the 15s production default.
	tool.ResolvePollInterval = 20 * time.Millisecond

	resCh := make(chan tools.Result, 1)
	go func() {
		// timeout_ms far exceeds the test's 2s ceiling, so a pass can
		// only come from the poll waking the Wait — never from a timeout.
		res, err := tool.Execute(ctx, json.RawMessage(`{
			"op":"ask",
			"question":"Proceed with delete?",
			"options":["Yes","No"],
			"timeout_ms":60000
		}`))
		if err != nil {
			t.Errorf("Execute: %v", err)
		}
		resCh <- res
	}()

	pending := waitPending(t, tool, ctx)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending interrupt, got %d", len(pending))
	}
	id := pending[0].InterruptID

	// Resolve WITHOUT Bus.Notify — the cross-runtime case. The owning
	// runtime (this process) must wake via the durable poll alone.
	if err := tool.Store.InterruptResolve(ctx, id, "Yes", store.InterruptResolvedByWebUI, nil); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	select {
	case res := <-resCh:
		if res.IsError {
			t.Fatalf("expected non-error result; got %+v", res)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatalf("result not JSON: %v (raw %q)", err, res.Text)
		}
		if out["answer"] != "Yes" {
			t.Errorf("answer=%v, want Yes", out["answer"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ask did not wake on cross-runtime resolve (durable poll missing?)")
	}
}

// answerOnCreateStore answers every interrupt the moment its row is created,
// before the ask that created it has returned from the store.
type answerOnCreateStore struct {
	store.Store
	bus *channels.Bus
}

func (s answerOnCreateStore) InterruptCreate(ctx context.Context, row store.InterruptRow) (string, error) {
	id, err := s.Store.InterruptCreate(ctx, row)
	if err != nil {
		return id, err
	}
	if err := s.Store.InterruptResolve(ctx, row.InterruptID, "Yes", store.InterruptResolvedByWebUI, nil); err != nil {
		return id, err
	}
	s.bus.Notify("intr:" + row.InterruptID)
	return id, nil
}

// An answer that lands as soon as the row exists — before the ask starts
// waiting — wakes the ask at once. The resolve-poll backstop is pushed out of
// reach, so only the answer's own Notify can wake it.
func TestInterruption_AskWakesOnAnAnswerThatBeatItsWait(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()
	tool.Store = answerOnCreateStore{Store: tool.Store, bus: tool.Bus}
	tool.ResolvePollInterval = time.Hour

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resCh := make(chan tools.Result, 1)
	go func() {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"ask","question":"Proceed?","timeout_ms":60000}`))
		resCh <- res
	}()

	select {
	case res := <-resCh:
		var out map[string]any
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil || res.IsError || out["answer"] != "Yes" {
			t.Fatalf("ask answered %+v, want the answer Yes", res)
		}
	case <-time.After(5 * time.Second):
		cancel()
		<-resCh
		t.Fatal("the ask missed an answer that landed before it started waiting")
	}
}

func TestInterruption_AskTimeout(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()

	// 50 ms timeout; no resolve will come.
	start := time.Now()
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"ask","question":"Hi?","timeout_ms":50}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Errorf("expected is_error=true on timeout; got %+v", res)
	}
	if !strings.Contains(res.Text, "timed_out") {
		t.Errorf("expected timed_out marker; got %q", res.Text)
	}
	if d := time.Since(start); d < 50*time.Millisecond || d > 2*time.Second {
		t.Errorf("timeout fired at %v (expected ~50ms)", d)
	}

	// Storage row should be finalised with status=timed_out.
	rows, _ := tool.Store.InterruptListByRun(ctx, tools.RunID(ctx), store.InterruptStatusTimedOut)
	if len(rows) != 1 {
		t.Errorf("expected 1 timed_out row, got %d", len(rows))
	}
}

func TestInterruption_AskCtxCancelMidBlock(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()

	ctx, cancel := context.WithCancel(ctx)
	resCh := make(chan tools.Result, 1)
	go func() {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"ask","question":"Hi?","timeout_ms":5000}`))
		resCh <- res
	}()
	waitPending(t, tool, ctx)
	cancel()

	select {
	case res := <-resCh:
		if !res.IsError {
			t.Errorf("expected is_error on ctx cancel; got %+v", res)
		}
		if !strings.Contains(res.Text, "cancelled") {
			t.Errorf("expected cancelled marker; got %q", res.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ask did not return after ctx cancel")
	}
}

func TestInterruption_NotifyIsFireAndForget(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()

	start := time.Now()
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"notify","message":"All done.","priority":"low"}`))
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("notify blocked for %v; expected near-instant", d)
	}
	if res.IsError {
		t.Errorf("notify returned error: %+v", res)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(res.Text), &out)
	if out["status"] != "delivered" {
		t.Errorf("status=%v, want delivered", out["status"])
	}
}

func TestInterruption_Cancel(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()

	// Kick off ask, then cancel it from another op call.
	resCh := make(chan tools.Result, 1)
	go func() {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"ask","question":"Hi?","timeout_ms":5000}`))
		resCh <- res
	}()
	pending := waitPending(t, tool, ctx)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending, got %d", len(pending))
	}
	id := pending[0].InterruptID

	// Agent-side cancel — should transition the row + notify the
	// blocked waiter to return promptly.
	cres, err := tool.Execute(ctx, json.RawMessage(`{
		"op":"cancel",
		"interruption_id":"`+id+`"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if cres.IsError {
		t.Errorf("cancel returned error: %+v", cres)
	}

	select {
	case res := <-resCh:
		if !res.IsError {
			t.Errorf("expected ask to return is_error after cancel; got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ask did not unblock after cancel op")
	}
}

func TestInterruption_OptionsRejectInvalidAnswerAtResolveLayer(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()

	// This test runs purely against the tool's create path + the
	// storage layer's validation isn't tested here (that's the
	// HTTP handler's job). What we DO assert: the options list
	// makes it into the stored row so the resolve handler can
	// validate against it.
	resCh := make(chan tools.Result, 1)
	go func() {
		res, _ := tool.Execute(ctx, json.RawMessage(`{
			"op":"ask",
			"question":"Yes or no?",
			"options":["Yes","No"],
			"timeout_ms":2000
		}`))
		resCh <- res
	}()
	pending := waitPending(t, tool, ctx)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending, got %d", len(pending))
	}
	if string(pending[0].Options) == "" || string(pending[0].Options) == "null" {
		t.Errorf("options not persisted: %q", string(pending[0].Options))
	}
	var opts []string
	if err := json.Unmarshal(pending[0].Options, &opts); err != nil || len(opts) != 2 || opts[0] != "Yes" {
		t.Errorf("options round-trip wrong: %v %v", opts, err)
	}
	// Clean up by cancelling the pending row.
	_ = tool.Store.InterruptFinish(ctx, pending[0].InterruptID, store.InterruptStatusCancelled, store.InterruptResolvedByAgentCancel)
	tool.Bus.Notify("intr:" + pending[0].InterruptID)
	<-resCh
}

func TestInterruption_MaxPendingEnforced(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()
	// Cap at 1 pending per run.
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Interruption = tools.NewInterruptionPolicyHolder(tools.InterruptionPolicyValue{Enabled: true, MaxPending: 1})
	})

	// First ask — creates pending row + blocks. Run in goroutine.
	resCh := make(chan tools.Result, 1)
	go func() {
		r, _ := tool.Execute(ctx, json.RawMessage(`{"op":"ask","question":"first","timeout_ms":2000}`))
		resCh <- r
	}()
	waitPending(t, tool, ctx)

	// Second ask — should refuse with max_pending error.
	r2, err := tool.Execute(ctx, json.RawMessage(`{"op":"ask","question":"second","timeout_ms":2000}`))
	if err != nil {
		t.Fatal(err)
	}
	if !r2.IsError {
		t.Errorf("expected is_error on second ask; got %+v", r2)
	}
	if !strings.Contains(r2.Text, "max_pending") {
		t.Errorf("expected max_pending refusal; got %q", r2.Text)
	}
	// Clean up — cancel the first.
	pending, _ := tool.Store.InterruptListByRun(ctx, tools.RunID(ctx), store.InterruptStatusPending)
	for _, p := range pending {
		_ = tool.Store.InterruptFinish(ctx, p.InterruptID, store.InterruptStatusCancelled, store.InterruptResolvedByAgentCancel)
		tool.Bus.Notify("intr:" + p.InterruptID)
	}
	<-resCh
}

func TestInterruption_EmitsPendingSSEEvent(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()

	// The emitter fires on the goroutine that calls tool.Execute below, so the
	// event is handed over on a channel and waited for, bounded.
	pendingEv := make(chan providers.Event, 1)
	ctx = tools.WithEventEmitter(ctx, func(e providers.Event) {
		if e.Type == providers.EventInterruptionPending {
			select {
			case pendingEv <- e:
			default:
			}
		}
	})

	resCh := make(chan tools.Result, 1)
	go func() {
		r, _ := tool.Execute(ctx, json.RawMessage(`{"op":"ask","question":"Hi?","timeout_ms":2000}`))
		resCh <- r
	}()

	select {
	case e := <-pendingEv:
		if e.Interruption == nil {
			t.Fatal("EventInterruptionPending carries no interruption")
		}
		if e.Interruption.Question != "Hi?" {
			t.Errorf("event Question=%q, want Hi?", e.Interruption.Question)
		}
		if e.Interruption.Kind != store.InterruptKindQuestion {
			t.Errorf("event Kind=%q, want question", e.Interruption.Kind)
		}
	case <-time.After(5 * time.Second):
		t.Error("EventInterruptionPending not emitted")
	}
	// Cleanup.
	pending, _ := tool.Store.InterruptListByRun(ctx, tools.RunID(ctx), store.InterruptStatusPending)
	for _, p := range pending {
		_ = tool.Store.InterruptFinish(ctx, p.InterruptID, store.InterruptStatusCancelled, store.InterruptResolvedByAgentCancel)
		tool.Bus.Notify("intr:" + p.InterruptID)
	}
	<-resCh
}

func TestInterruption_RunIDMissingFromCtx(t *testing.T) {
	tool, _, _, cleanup := interruptionFixture(t)
	defer cleanup()
	// Build a ctx with policy but NO RunID — should surface a clear
	// "server wiring bug" error instead of silently creating
	// dangling rows.
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "alice", AgentID: "a_test"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Interruption = tools.NewInterruptionPolicyHolder(tools.InterruptionPolicyValue{Enabled: true})
	})

	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"ask","question":"Hi?"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Errorf("expected is_error on missing RunID; got %+v", res)
	}
	if !strings.Contains(res.Text, "run id missing") {
		t.Errorf("expected run-id error; got %q", res.Text)
	}
}

func TestInterruption_StoreAlreadyTerminalNotPanic(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()

	// Cancel against an already-terminal row returns a non-error
	// tool result with was_pending=false.
	id := store.MintInterruptID(time.Now())
	if _, err := tool.Store.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: id, RunID: tools.RunID(ctx), UserID: "alice", AgentID: "a_test",
		Question: "Hi?", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = tool.Store.InterruptFinish(ctx, id, store.InterruptStatusCancelled, store.InterruptResolvedByAgentCancel)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"cancel","interruption_id":"`+id+`"}`))
	if res.IsError {
		t.Errorf("cancel of already-terminal should NOT be is_error; got %+v", res)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(res.Text), &out)
	if out["was_pending"] != false {
		t.Errorf("expected was_pending=false; got %v", out["was_pending"])
	}
}

// Ensure errors.Is / errors.As behave on the new ErrInterruptAlreadyTerminal
// sentinel — surfaces in cancel-of-already-cancelled path.
func TestStoreSentinelErrCheck(t *testing.T) {
	err := store.ErrInterruptAlreadyTerminal
	if !errors.Is(err, store.ErrInterruptAlreadyTerminal) {
		t.Error("errors.Is failed on direct sentinel")
	}
}

// A question or a notice is stored for the person it is for. A no-trace run
// stores none of what it says, so it may send neither; nothing is written.
func TestInterruption_ANoTraceRunMayNotAskOrNotify(t *testing.T) {
	tool, ctx, runID, cleanup := interruptionFixture(t)
	defer cleanup()
	quiet := tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "alice", AgentID: "a_test", Retention: retentionmode.None})

	for _, call := range []string{
		`{"op":"ask","question":"a secret question?","timeout_ms":50}`,
		`{"op":"notify","message":"a secret notice"}`,
	} {
		res, err := tool.Execute(quiet, json.RawMessage(call))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(res.Text, "no-trace") {
			t.Errorf("%s: result = %+v, want it refused as a no-trace run", call, res)
		}
	}
	for _, status := range []string{store.InterruptStatusPending, ""} {
		rows, err := tool.Store.InterruptListByRun(ctx, runID, status)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 0 {
			t.Errorf("a refused interruption wrote %d row(s) (status %q)", len(rows), status)
		}
	}
	// The same run with an ordinary mode is not refused that way.
	if res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"notify","message":"hello"}`)); strings.Contains(res.Text, "no-trace") {
		t.Errorf("an ordinary run was refused as no-trace: %s", res.Text)
	}
}
