package loop

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// slotCtx is a run's ctx holding the only slot of its own semaphore, ended by
// the returned release.
func slotCtx(t *testing.T) (context.Context, *concurrency.Semaphore, func()) {
	t.Helper()
	sem := concurrency.New(1, 8, 0)
	rs := &concurrency.RunSlot{}
	release, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "alice", Slot: rs})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(concurrency.WithRunSlot(context.Background(), rs))
	t.Cleanup(cancel)
	return ctx, sem, release
}

func waitSlotStats(t *testing.T, sem *concurrency.Semaphore, active, queued, parked int) {
	t.Helper()
	var st concurrency.Stats
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		st = sem.Stats()
		if st.Active == active && st.Queued == queued && st.Parked == parked {
			return
		}
	}
	t.Fatalf("active=%d queued=%d parked=%d, want %d/%d/%d", st.Active, st.Queued, st.Parked, active, queued, parked)
}

// A run held for review lends its slot, and holds one again for the turn the
// reviewer's feedback starts.
func TestRun_AReviewHoldLendsTheRunSlot(t *testing.T) {
	ctx, sem, release := slotCtx(t)
	r := startReviewRun(t, ctx, nil)
	r.waitFor(t, providers.EventAwaitingReview)
	waitSlotStats(t, sem, 0, 0, 1)
	endOther, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "bob", Reject: true})
	if err != nil {
		t.Fatalf("no run could start beside the held one: %v", err)
	}
	r.q <- verdict(steer.KindReject, "again")
	r.waitFor(t, providers.EventQueued)
	waitSlotStats(t, sem, 1, 1, 0)
	if r.prov.calls() != 1 {
		t.Errorf("calls = %d: the run computed without a slot", r.prov.calls())
	}
	endOther()
	r.waitFor(t, providers.EventAdmitted)
	r.waitFor(t, providers.EventAwaitingReview)
	r.q <- verdict(steer.KindApprove, "")
	r.result(t)
	release()
	waitSlotStats(t, sem, 0, 0, 0)
}

// A pause declared while a woken run waits for a slot records it as paused,
// and the run goes on after the lift: neither waits for the other.
func TestRun_ARunWaitingForItsSlotTakesPartInAPause(t *testing.T) {
	ctx, sem, release := slotCtx(t)
	defer release()
	gate := newIdleGate()
	r := startReviewRun(t, ctx, func(o *RunOptions) { o.Review, o.Interactive, o.PauseGate = false, true, gate })
	r.waitFor(t, providers.EventAwaitingInput)
	waitSlotStats(t, sem, 0, 0, 1)
	endOther, err := sem.Admit(context.Background(), concurrency.AdmitRequest{Reject: true})
	if err != nil {
		t.Fatal(err)
	}
	r.q <- steer.Message{Text: "go on"}
	r.waitFor(t, providers.EventQueued)
	gate.declare()
	waitCount(t, "paused records", gate.paused.Load, 1)
	gate.lift()
	waitCount(t, "paused records after the lift", gate.paused.Load, 0)
	endOther()
	r.waitFor(t, providers.EventAwaitingInput)
	if r.prov.calls() != 2 {
		t.Errorf("calls = %d, want the next turn answered", r.prov.calls())
	}
}

// OnSlotIdle brackets the time a woken run has no slot, so what it guards (a
// session's cluster lock) is not kept while the run queues.
func TestRun_OnSlotIdleBracketsAWaitForTheSlot(t *testing.T) {
	ctx, sem, release := slotCtx(t)
	defer release()
	var idle atomic.Bool
	r := startReviewRun(t, ctx, func(o *RunOptions) {
		o.Review, o.Interactive, o.OnSlotIdle = false, true, idle.Store
	})
	r.waitFor(t, providers.EventAwaitingInput)
	waitSlotStats(t, sem, 0, 0, 1)
	endOther, err := sem.Admit(context.Background(), concurrency.AdmitRequest{Reject: true})
	if err != nil {
		t.Fatal(err)
	}
	idle.Store(false) // as an operator's turn takes the lock back
	r.q <- steer.Message{Text: "go on"}
	r.waitFor(t, providers.EventQueued)
	if !idle.Load() {
		t.Error("not told the run waits without a slot")
	}
	endOther()
	r.waitFor(t, providers.EventAdmitted)
	for deadline := time.Now().Add(2 * time.Second); r.prov.calls() < 2 && time.Now().Before(deadline); {
		time.Sleep(2 * time.Millisecond)
	}
	r.waitFor(t, providers.EventAwaitingInput)
	waitSlotStats(t, sem, 0, 0, 1)
	if !idle.Load() {
		t.Error("the next park did not report the lent slot")
	}
}

// Work that computes under the run's slot keeps it: the run's children take
// none of their own.
func TestLendSlot_KeepsTheSlotWhileSomethingComputesUnderIt(t *testing.T) {
	ctx, sem, release := slotCtx(t)
	defer release()
	bg := tools.NewBackground(ctx)
	ctx = tools.WithBackground(ctx, bg)
	if _, err := bg.Start(ctx, tools.ChildSpec{RunID: "r_child", Agent: "child"}); err != nil {
		t.Fatal(err)
	}
	inUse := false
	opts := &RunOptions{SlotInUse: func() bool { return inUse }}
	retry := lendSlot(ctx, opts)
	if retry == nil || sem.Stats().Active != 1 {
		t.Fatalf("lent with a background child running (retry=%v, %+v)", retry != nil, sem.Stats())
	}
	bg.Finish("r_child", tools.ChildCompleted, tools.ChildResult{})
	select {
	case <-retry:
	default:
		t.Fatal("the child's end does not ask again")
	}
	inUse = true
	if lendSlot(ctx, opts); sem.Stats().Active != 1 {
		t.Fatal("lent with the slot in use outside the loop")
	}
	inUse = false
	if lendSlot(ctx, opts); sem.Stats().Parked != 1 {
		t.Fatal("not lent with nothing left computing")
	}
	// A sub-agent's ctx carries no slot: it can lend none of its parent's.
	if lendSlot(concurrency.WithRunSlot(ctx, nil), opts) != nil {
		t.Fatal("a run with no slot was told to ask again")
	}
}

// askTool stands in for the Interruption tool: its call waits for a person.
type askTool struct {
	name   string
	asked  chan struct{}
	answer chan struct{}
}

func (a askTool) Name() string                 { return a.name }
func (a askTool) Description() string          { return "asks" }
func (a askTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (a askTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	tools.PersonWaitBegins(ctx)
	a.asked <- struct{}{}
	select {
	case <-a.answer:
	case <-ctx.Done():
	}
	return tools.Result{Text: "yes"}, nil
}

// A question to a person lends the slot when it is the turn's only call.
// Beside another call, or from a tool that is not the question tool (one that
// runs others would be computing), it does not.
func TestDispatch_OnlyALoneQuestionLendsTheRunSlot(t *testing.T) {
	for name, tc := range map[string]struct {
		tool  string
		calls int
		lent  int
	}{
		"a lone question":         {interruptionToolName, 1, 1},
		"beside another call":     {interruptionToolName, 2, 0},
		"a tool that runs others": {"TeamDef", 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, sem, release := slotCtx(t)
			defer release()
			ask := askTool{name: tc.tool, asked: make(chan struct{}, 2), answer: make(chan struct{})}
			opts := &RunOptions{Dispatcher: tools.NewDispatcher([]tools.Tool{ask})}
			var pending []providers.ToolUse
			for i := range tc.calls {
				pending = append(pending, providers.ToolUse{ID: string(rune('a' + i)), Name: tc.tool, Input: json.RawMessage(`{}`)})
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				dispatchInterruptible(ctx, opts, pending, 2, HookIdentity(ctx, "a", 0), func(providers.Event) {})
			}()
			for range tc.calls {
				<-ask.asked
			}
			waitSlotStats(t, sem, 1-tc.lent, 0, tc.lent)
			close(ask.answer)
			<-done
			if err := takeSlotBack(ctx, opts, func(providers.Event) {}); err != nil {
				t.Fatal(err)
			}
			waitSlotStats(t, sem, 1, 0, 0)
		})
	}
}

// The stateful loop parks and goes on by the same rules.
func TestRun_Stateful_AnIdleRunLendsItsSlotAndTakesItBack(t *testing.T) {
	ctx, sem, release := slotCtx(t)
	defer release()
	q := make(chan steer.Message, 4)
	sink := newEventSink()
	prov := &actionScriptProvider{scripts: []string{
		`{"patch":{},"done":true,"final":"one"}`,
		`{"patch":{},"done":true,"final":"two"}`,
	}}
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer close(done)
		_, _ = Run(ctx, RunOptions{Provider: prov, Model: "x", Segments: statefulTaskSegs(), Context: statefulCtx(nil),
			Interactive: true, SteerQueue: q, OnEvent: sink.emit})
	}()
	sink.waitFor(t, providers.EventAwaitingInput, 3*time.Second)
	waitSlotStats(t, sem, 0, 0, 1)
	endOther, err := sem.Admit(context.Background(), concurrency.AdmitRequest{Reject: true})
	if err != nil {
		t.Fatal(err)
	}
	q <- steer.Message{Text: "and then?"}
	sink.waitFor(t, providers.EventQueued, 3*time.Second)
	waitSlotStats(t, sem, 1, 1, 0)
	endOther()
	sink.waitFor(t, providers.EventAdmitted, 3*time.Second)
	sink.waitFor(t, providers.EventAwaitingInput, 3*time.Second)
	waitSlotStats(t, sem, 0, 0, 1)
	cancel()
	<-done
}
