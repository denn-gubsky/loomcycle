package loop

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
		o.Review, o.Interactive = false, true
		o.OnSlotIdle = func() { idle.Store(true) }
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
	defer tools.PersonWaitBegins(ctx)()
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
			if err := takeSlotBack(ctx, opts, nil, func(providers.Event) {}); err != nil {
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

// A question asked while a background child runs keeps the slot for the child,
// and lends it as the child ends, not only when the answer comes.
func TestDispatch_AQuestionLendsTheSlotWhenTheLastChildEnds(t *testing.T) {
	ctx, sem, release := slotCtx(t)
	defer release()
	bg := tools.NewBackground(ctx)
	ctx = tools.WithBackground(ctx, bg)
	if _, err := bg.Start(ctx, tools.ChildSpec{RunID: "r_child", Agent: "child"}); err != nil {
		t.Fatal(err)
	}
	ask := askTool{name: interruptionToolName, asked: make(chan struct{}, 1), answer: make(chan struct{})}
	opts := &RunOptions{Dispatcher: tools.NewDispatcher([]tools.Tool{ask})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		dispatchInterruptible(ctx, opts, []providers.ToolUse{{ID: "a", Name: interruptionToolName, Input: json.RawMessage(`{}`)}},
			1, HookIdentity(ctx, "a", 0), func(providers.Event) {})
	}()
	<-ask.asked
	waitSlotStats(t, sem, 1, 0, 0)
	bg.Finish("r_child", tools.ChildCompleted, tools.ChildResult{})
	waitSlotStats(t, sem, 0, 0, 1)
	close(ask.answer)
	<-done
	if err := takeSlotBack(ctx, opts, nil, func(providers.Event) {}); err != nil {
		t.Fatal(err)
	}
	waitSlotStats(t, sem, 1, 0, 0)
}

// A question answered while its child still runs lends nothing afterwards: the
// run is computing again.
func TestDispatch_AnAnsweredQuestionLendsNothingLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, sem, release := slotCtx(t)
		defer release()
		bg := tools.NewBackground(ctx)
		ctx = tools.WithBackground(ctx, bg)
		if _, err := bg.Start(ctx, tools.ChildSpec{RunID: "r_child", Agent: "child"}); err != nil {
			t.Fatal(err)
		}
		ends := (&RunOptions{}).personWait(ctx, []providers.ToolUse{{Name: interruptionToolName}})()
		ends()
		bg.Finish("r_child", tools.ChildCompleted, tools.ChildResult{})
		time.Sleep(50 * time.Millisecond)
		waitSlotStats(t, sem, 1, 0, 0)
	})
}

// wakeTakesTheSlotBack has another run hold the only slot, wakes the parked
// run, and checks it does not call its model until it has a slot.
func wakeTakesTheSlotBack(t *testing.T, sem *concurrency.Semaphore, calls func() int, wake func()) {
	t.Helper()
	waitSlotStats(t, sem, 0, 0, 1)
	before := calls()
	endOther, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "bob", Reject: true})
	if err != nil {
		t.Fatal(err)
	}
	wake()
	waitSlotStats(t, sem, 1, 1, 0)
	if n := calls(); n != before {
		t.Errorf("the woken run called its model without a slot")
	}
	endOther()
	waitFor(t, func() bool { return calls() == before+1 })
	waitSlotStats(t, sem, 0, 0, 1)
}

func TestRun_AChannelWakeTakesTheRunSlotBack(t *testing.T) {
	ctx, sem, release := slotCtx(t)
	defer release()
	var log settleLog
	r := startParkedRunCtx(t, ctx, nil)
	wakeTakesTheSlotBack(t, sem, r.calls, func() { r.q <- log.delivery("alerts", true, "server down") })
}

// A child keeps the slot in use until it ends, and its end wakes the run at
// once, so the wake finds the slot lent only when a pause held it back.
func TestRun_AChildWakeAfterAPauseTakesTheRunSlotBack(t *testing.T) {
	ctx, sem, release := slotCtx(t)
	defer release()
	gate := newIdleGate()
	r := startChildWakeRunCtx(t, ctx, [][]providers.Event{
		toolTurn(spawnCall("s1", `{"ids":["r_1"],"notify":true}`)),
		endTurn("waiting"),
		endTurn("the helper is done"),
	}, func(o *RunOptions, _ *childWakeRun) { o.PauseGate = gate })
	r.waitParks(t, 1)
	waitSlotStats(t, sem, 1, 0, 0)
	gate.declare()
	waitCount(t, "paused records", gate.paused.Load, 1)
	r.tool.finish("r_1")
	wakeTakesTheSlotBack(t, sem, r.calls, gate.lift)
	if n := len(r.wakeNotes()); n != 1 {
		t.Errorf("wake notes = %d, want the turn to be the child's", n)
	}
}

// A stop reaches a woken run while it waits for a slot: its turn ends before it
// computes, the run parks again with its slot lent, and its next message is
// answered.
func TestRun_TurnCancelWhileWaitingForTheRunSlotParksTheRun(t *testing.T) {
	ctx, sem, release := slotCtx(t)
	defer release()
	q := make(chan steer.Message, 4)
	armed := make(chan context.CancelCauseFunc, 8)
	sink := newEventSink()
	prov := &reviewProvider{}
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer close(done)
		_, _ = Run(ctx, turnCancelOpts(prov, nil, q, armed, sink))
	}()
	defer func() { cancel(); <-done }()
	sink.waitFor(t, providers.EventAwaitingInput, 3*time.Second)
	waitSlotStats(t, sem, 0, 0, 1)
	<-armed // the first turn's
	endOther, err := sem.Admit(context.Background(), concurrency.AdmitRequest{Reject: true})
	if err != nil {
		t.Fatal(err)
	}
	q <- steer.Message{Text: "go on"}
	sink.waitFor(t, providers.EventQueued, 3*time.Second)
	select {
	case stop := <-armed:
		stop(TurnCancelCause("stopped"))
	case <-time.After(3 * time.Second):
		t.Fatal("nothing to stop while the run waits for its slot")
	}
	sink.waitFor(t, providers.EventTurnCancelled, 3*time.Second)
	sink.waitFor(t, providers.EventAwaitingInput, 3*time.Second)
	waitSlotStats(t, sem, 1, 0, 1)
	if n := prov.calls(); n != 1 {
		t.Errorf("calls = %d: the stopped turn reached the model", n)
	}
	endOther()
	q <- steer.Message{Text: "now go on"}
	sink.waitFor(t, providers.EventAwaitingInput, 3*time.Second)
	if n := prov.calls(); n != 2 {
		t.Errorf("calls = %d, want the next message answered", n)
	}
}

// Work beside a parked run may take its slot back. The run still says it is
// about to compute, or it would go on without what it let go meanwhile.
func TestTakeSlotBack_ReportsASlotTakenBackDuringTheWait(t *testing.T) {
	ctx, sem, release := slotCtx(t)
	defer release()
	idle := false
	opts := &RunOptions{
		OnSlotIdle: func() { idle = true },
		OnSlotBack: func() func(context.Context) error {
			return func(context.Context) error { idle = false; return nil }
		},
	}
	lendSlot(ctx, opts)
	if !idle || !concurrency.RunSlotFrom(ctx).TryReclaim() {
		t.Fatal("the slot was not lent and taken back")
	}
	if err := takeSlotBack(ctx, opts, nil, func(ev providers.Event) { t.Errorf("event %s", ev.Type) }); err != nil {
		t.Fatal(err)
	}
	if idle {
		t.Error("not told the run computes again")
	}
	waitSlotStats(t, sem, 1, 0, 0)
}

// A program that takes a question's lent slot back, and is done with it, does
// not leave the slot held until the answer: the wait lends it again.
func TestDispatch_AQuestionLendsAgainAfterAProgramTookTheSlotBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := parkHeartbeatInterval
		parkHeartbeatInterval = 10 * time.Millisecond
		defer func() { parkHeartbeatInterval = old }()
		ctx, sem, release := slotCtx(t)
		defer release()
		ends := (&RunOptions{}).personWait(ctx, []providers.ToolUse{{Name: interruptionToolName}})()
		waitSlotStats(t, sem, 0, 0, 1)
		time.Sleep(50 * time.Millisecond) // several ticks: the wait must outlast its first lend
		letGo, _, err := concurrency.RunSlotFrom(ctx).Hold(ctx)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		waitSlotStats(t, sem, 1, 0, 0) // not lent under the program's call
		letGo()
		waitSlotStats(t, sem, 0, 0, 1)
		ends()
	})
}

// What a woken run takes back once it holds its slot (a session's cluster lock)
// may be a wait of its own. A stop of the turn, a cancel of the run and a
// runtime pause reach the run during it, as they do while it waits for a slot.
func TestRun_AWaitForWhatWasLetGoTakesStopsCancelsAndPauses(t *testing.T) {
	setup := func(t *testing.T) (r *reviewRun, ctxCancel func(), taking <-chan struct{}, grant chan struct{}, armed chan context.CancelCauseFunc, gate *idleGate, sem *concurrency.Semaphore) {
		ctx, sem, release := slotCtx(t)
		t.Cleanup(release)
		ctx, cancel := context.WithCancel(ctx)
		took, grant := make(chan struct{}, 8), make(chan struct{})
		armed, gate = make(chan context.CancelCauseFunc, 8), newIdleGate()
		var lost atomic.Bool
		r = startReviewRun(t, ctx, func(o *RunOptions) {
			o.Review, o.Interactive, o.PauseGate = false, true, gate
			o.ArmTurnCancel = func(c context.CancelCauseFunc) func() { armed <- c; return func() {} }
			o.OnSlotIdle = func() { lost.Store(true) }
			o.OnSlotBack = func() func(context.Context) error {
				if !lost.Load() {
					return nil
				}
				return func(ctx context.Context) error {
					took <- struct{}{}
					select {
					case <-grant:
						lost.Store(false)
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
		})
		r.waitFor(t, providers.EventAwaitingInput)
		waitSlotStats(t, sem, 0, 0, 1)
		<-armed // the first turn's
		r.q <- steer.Message{Text: "go on"}
		<-took
		return r, cancel, took, grant, armed, gate, sem
	}
	t.Run("stop", func(t *testing.T) {
		r, _, taking, grant, armed, _, sem := setup(t)
		select {
		case stop := <-armed:
			stop(TurnCancelCause("stopped"))
		case <-time.After(3 * time.Second):
			t.Fatal("nothing to stop during the wait")
		}
		r.waitFor(t, providers.EventTurnCancelled)
		r.waitFor(t, providers.EventAwaitingInput)
		waitSlotStats(t, sem, 0, 0, 1)
		if n := r.prov.calls(); n != 1 {
			t.Errorf("calls = %d: the stopped turn reached the model", n)
		}
		r.q <- steer.Message{Text: "now go on"}
		<-taking
		close(grant)
		r.waitFor(t, providers.EventAwaitingInput)
		if n := r.prov.calls(); n != 2 {
			t.Errorf("calls = %d, want the next message answered", n)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		r, cancel, _, _, _, _, _ := setup(t)
		cancel()
		select {
		case <-r.done:
		case <-time.After(3 * time.Second):
			t.Fatal("the cancelled run did not end")
		}
		if n := r.prov.calls(); n != 1 {
			t.Errorf("calls = %d: the cancelled run reached the model", n)
		}
	})
	t.Run("pause", func(t *testing.T) {
		r, _, _, grant, _, gate, _ := setup(t)
		gate.declare()
		waitCount(t, "paused records", gate.paused.Load, 1)
		gate.lift()
		waitCount(t, "paused records after the lift", gate.paused.Load, 0)
		close(grant)
		r.waitFor(t, providers.EventAwaitingInput)
		if n := r.prov.calls(); n != 2 {
			t.Errorf("calls = %d, want the turn answered", n)
		}
	})
}
