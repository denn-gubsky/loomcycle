package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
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

func TestInterruption_RefusalsNameTheirCause(t *testing.T) {
	tool, ctx, runID, cleanup := interruptionFixture(t)
	defer cleanup()
	// The timeout ends an ask that is wrongly let through.
	const ask = `{"op":"ask","question":"hi?","timeout_ms":50}`
	with := func(ctx context.Context, p tools.InterruptionPolicyValue) context.Context {
		return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
			rp.Interruption = tools.NewInterruptionPolicyHolder(p)
		})
	}
	noRun := with(tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentity(ctx)),
		tools.InterruptionPolicyValue{Enabled: true})
	for _, tc := range []struct {
		name, call, mentions string
		ctx                  context.Context
	}{
		{"not enabled for the agent", ask, "not enabled", with(ctx, tools.InterruptionPolicyValue{})},
		// A wiring fault of the server: said plainly, never a row of no run.
		{"no run id", ask, "run id missing", noRun},
		{"no question", `{"op":"ask"}`, "question", ctx},
		{"no message", `{"op":"notify"}`, "required field: message", ctx},
		{"no interruption to cancel", `{"op":"cancel"}`, "interruption_id", ctx},
		{"cancel of an unknown interruption", `{"op":"cancel","interruption_id":"nope"}`, `"nope" not found`, ctx},
		{"no op", `{}`, "required field: op", ctx},
		{"unknown op", `{"op":"shout"}`, "ask, notify, cancel", ctx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantRefused(t, execDef(t, tool, tc.ctx, tc.call), tc.call, tc.mentions)
		})
	}
	if rows, err := tool.Store.InterruptListByRun(ctx, runID, ""); err != nil || len(rows) != 0 {
		t.Errorf("the refused calls wrote %d row(s) (%v)", len(rows), err)
	}
}

// startAsk runs an ask on another goroutine, as the loop would, and returns its
// pending row and a func that waits for the ask's answer. The ask's own timeout
// is far past that wait, so an answer never comes from the timeout.
func startAsk(t *testing.T, tool *Interruption, ctx context.Context) (store.InterruptRow, func() tools.Result) {
	t.Helper()
	ctx, stop := context.WithCancel(ctx)
	answered := make(chan tools.Result, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		res, err := tool.Execute(ctx, json.RawMessage(
			`{"op":"ask","question":"Proceed with delete?","options":["Yes","No"],"timeout_ms":60000}`))
		if err != nil {
			t.Errorf("Execute: %v", err)
		}
		answered <- res
	}()
	t.Cleanup(func() { stop(); <-done })
	pending := waitPending(t, tool, ctx)
	if len(pending) != 1 {
		t.Fatalf("%d pending interrupts, want 1", len(pending))
	}
	return pending[0], func() tools.Result {
		t.Helper()
		select {
		case res := <-answered:
			return res
		case <-time.After(5 * time.Second):
			t.Fatal("the ask did not wake")
			return tools.Result{}
		}
	}
}

// What ends a blocked ask, and what the agent is told.
func TestInterruption_AskBlocksUntilItIsEnded(t *testing.T) {
	webui := store.InterruptResolvedByWebUI
	for _, tc := range []struct {
		name string
		// end ends the ask; cancel cancels the context it runs under.
		end     func(tool *Interruption, ctx context.Context, cancel func(), id string) error
		poll    time.Duration
		refused string
		want    map[string]any
	}{
		{name: "answered",
			end: func(tool *Interruption, ctx context.Context, _ func(), id string) error {
				err := tool.Store.InterruptResolve(ctx, id, "Yes", webui, nil)
				tool.Bus.Notify("intr:" + id)
				return err
			},
			want: map[string]any{"answer": "Yes", "resolved_by": webui}},
		// The answer lands on ANOTHER runtime: the row is resolved, and this
		// process's Bus is never told. The poll of the row wakes the ask (F15).
		{name: "answered on another runtime", poll: 20 * time.Millisecond,
			end: func(tool *Interruption, ctx context.Context, _ func(), id string) error {
				return tool.Store.InterruptResolve(ctx, id, "Yes", webui, nil)
			},
			want: map[string]any{"answer": "Yes", "resolved_by": webui}},
		// Not an error (RFC BH P2): the agent proceeds without an answer, where
		// an error would make it retry or abort. The options need no valid one.
		{name: "declined",
			end: func(tool *Interruption, ctx context.Context, _ func(), id string) error {
				err := tool.Store.InterruptFinish(ctx, id, store.InterruptStatusDeclined, webui)
				tool.Bus.Notify("intr:" + id)
				return err
			},
			want: map[string]any{"declined": true, "resolved_by": webui}},
		{name: "cancelled by the agent",
			end: func(tool *Interruption, ctx context.Context, _ func(), id string) error {
				res, err := tool.Execute(ctx, json.RawMessage(`{"op":"cancel","interruption_id":"`+id+`"}`))
				if err == nil && res.IsError {
					err = errors.New(res.Text)
				}
				return err
			},
			refused: "cancelled"},
		{name: "the run is cancelled",
			end: func(_ *Interruption, _ context.Context, cancel func(), _ string) error {
				cancel()
				return nil
			},
			refused: "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool, ctx, _, cleanup := interruptionFixture(t)
			defer cleanup()
			// Out of reach unless the row is about the poll, so that a lost
			// Notify is not hidden by it.
			tool.ResolvePollInterval = time.Hour
			if tc.poll != 0 {
				tool.ResolvePollInterval = tc.poll
			}
			askCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			row, answer := startAsk(t, tool, askCtx)
			must(t, tc.end(tool, ctx, cancel, row.InterruptID))
			res := answer()
			if tc.refused != "" {
				wantRefused(t, res, "the ask", tc.refused)
				return
			}
			if res.IsError {
				t.Fatalf("the ask failed: %s", res.Text)
			}
			out := decodeResult(t, res.Text)
			for k, want := range tc.want {
				if out[k] != want {
					t.Errorf("%s = %v, want %v (%s)", k, out[k], want, res.Text)
				}
			}
		})
	}
}

// The resolve handler checks an answer against the stored options.
func TestInterruption_AskStoresItsOptions(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()
	row, _ := startAsk(t, tool, ctx)
	var opts []string
	if err := json.Unmarshal(row.Options, &opts); err != nil || !slices.Equal(opts, []string{"Yes", "No"}) {
		t.Errorf("stored options = %s (%v), want Yes and No", row.Options, err)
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

func TestInterruption_MaxPendingEnforced(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Interruption = tools.NewInterruptionPolicyHolder(tools.InterruptionPolicyValue{Enabled: true, MaxPending: 1})
	})
	startAsk(t, tool, ctx)
	wantRefused(t, execDef(t, tool, ctx, `{"op":"ask","question":"second","timeout_ms":2000}`),
		"a second ask", "max_pending")
}

func TestInterruption_EmitsPendingSSEEvent(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()
	// The ask emits on its own goroutine, so the event is handed over.
	pendingEv := make(chan providers.Event, 1)
	ctx = tools.WithEventEmitter(ctx, func(e providers.Event) {
		if e.Type == providers.EventInterruptionPending {
			select {
			case pendingEv <- e:
			default:
			}
		}
	})
	row, _ := startAsk(t, tool, ctx)

	select {
	case e := <-pendingEv:
		if e.Interruption == nil {
			t.Fatal("EventInterruptionPending carries no interruption")
		}
		if e.Interruption.Question != row.Question {
			t.Errorf("event Question = %q, want %q", e.Interruption.Question, row.Question)
		}
		if e.Interruption.Kind != store.InterruptKindQuestion {
			t.Errorf("event Kind = %q, want question", e.Interruption.Kind)
		}
	case <-time.After(5 * time.Second):
		t.Error("EventInterruptionPending not emitted")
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
