package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// waitSlots waits until the semaphore reads want (its counters only), and
// fails with what it reads when it never does.
func waitSlots(t *testing.T, sem *concurrency.Semaphore, active, queued, lent int) {
	t.Helper()
	var st concurrency.Stats
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		st = sem.Stats()
		if st.Active == active && st.Queued == queued && st.Lent == lent {
			return
		}
	}
	t.Fatalf("slots: active=%d queued=%d lent=%d, want %d/%d/%d", st.Active, st.Queued, st.Lent, active, queued, lent)
}

// parkChat starts an interactive run and returns once it waits for its
// operator.
func (g *goldenServer) parkChat() *goldenResp {
	g.t.Helper()
	r := g.post("/v1/runs", goldenRunBody("term", "first turn", `"interactive":true`))
	r.until(g.t, "awaiting_input", 1)
	return r
}

// H-4: as many idle chats as there are run slots do not stop another run. An
// interactive run waiting for its operator computes nothing, so it lends its
// slot for as long as it waits.
func TestHandleRuns_IdleChatsDoNotStopAnotherRun(t *testing.T) {
	g := newGoldenServer(t, goldenOpts{maxRuns: 2})
	for range 2 {
		g.parkChat()
	}
	next := g.post("/v1/runs", goldenRunBody("plain", "hi", ""))
	next.until(t, "done", 1)
	next.drain(t)
	if next.status != http.StatusOK {
		t.Fatalf("a run started beside idle chats: %d %s", next.status, next.body)
	}
	_, runID, _ := next.ids(t)
	waitRunStatus(t, g.st, runID, store.RunCompleted)
	waitSlots(t, g.srv.sem, 0, 0, 2)
}

// Idle chats past max_queue_depth do not refuse new runs either: they do not
// count against the queue bound.
func TestHandleRuns_IdleChatsPastTheQueueBoundDoNotRefuseANewRun(t *testing.T) {
	g := newGoldenServer(t, goldenOpts{maxRuns: 1})
	g.srv.sem.SetCaps(1, 2)
	for range 4 {
		g.parkChat()
	}
	next := g.post("/v1/runs", goldenRunBody("plain", "hi", ""))
	next.until(t, "done", 1)
	next.drain(t)
	waitSlots(t, g.srv.sem, 0, 0, 4)
}

// A chat woken while every slot is busy waits for one, says so with the queued
// and admitted events a new run uses, and then answers the message it took:
// the message is never dropped, whatever the queue bound.
func TestHandleRuns_AChatWokenWithNoSlotFreeWaitsAndThenAnswers(t *testing.T) {
	g := newGoldenServer(t, goldenOpts{maxRuns: 1})
	chat := g.parkChat()
	_, chatID, _ := chat.ids(t)
	waitSlots(t, g.srv.sem, 0, 0, 1)
	holder := g.post("/v1/runs", goldenRunBody("plain", "HOLD", ""))
	holder.until(t, "text", 1)
	// The queue bound is reached: a new run would be refused now, a woken
	// chat is not.
	g.srv.sem.SetCaps(1, 0)

	in := g.post("/v1/runs/"+chatID+"/input", `{"text":"second turn"}`)
	in.drain(t)
	if in.status != http.StatusOK && in.status != http.StatusAccepted {
		t.Fatalf("input to the idle chat: %d %s", in.status, in.body)
	}
	chat.until(t, "queued", 1)
	waitSlots(t, g.srv.sem, 1, 1, 0)
	if run, err := g.st.GetRun(context.Background(), chatID); err != nil || run.Status != store.RunRunning {
		t.Errorf("the waiting chat's status = %q (%v), want running", run.Status, err)
	}
	if _, ok := g.prov.sawCall("second turn"); ok {
		t.Error("the chat called its model without a run slot")
	}

	g.gate <- struct{}{}
	holder.drain(t)
	chat.until(t, "admitted", 1)
	chat.until(t, "awaiting_input", 2)
	if _, ok := g.prov.sawCall("second turn"); !ok {
		t.Error("the message the chat took was never answered")
	}
	waitSlots(t, g.srv.sem, 0, 0, 1)
}

// Every way an idle chat can end gives back exactly what it holds.
func TestHandleRuns_EveryEndOfAnIdleChatLeavesNoSlotHeld(t *testing.T) {
	t.Run("cancelled while idle", func(t *testing.T) {
		g := newGoldenServer(t, goldenOpts{maxRuns: 1})
		chat := g.parkChat()
		agentID, runID, _ := chat.ids(t)
		waitSlots(t, g.srv.sem, 0, 0, 1)
		g.post("/v1/agents/"+agentID+"/cancel", "").drain(t)
		waitRunStatus(t, g.st, runID, store.RunCancelled)
		waitSlots(t, g.srv.sem, 0, 0, 0)
	})
	t.Run("cancelled while waiting for a slot", func(t *testing.T) {
		g := newGoldenServer(t, goldenOpts{maxRuns: 1})
		chat := g.parkChat()
		agentID, runID, _ := chat.ids(t)
		waitSlots(t, g.srv.sem, 0, 0, 1)
		holder := g.post("/v1/runs", goldenRunBody("plain", "HOLD", ""))
		holder.until(t, "text", 1)
		g.post("/v1/runs/"+runID+"/input", `{"text":"second turn"}`).drain(t)
		waitSlots(t, g.srv.sem, 1, 1, 0)
		g.post("/v1/agents/"+agentID+"/cancel", "").drain(t)
		waitRunStatus(t, g.st, runID, store.RunCancelled)
		waitSlots(t, g.srv.sem, 1, 0, 0)
		g.gate <- struct{}{}
		holder.drain(t)
		waitSlots(t, g.srv.sem, 0, 0, 0)
	})
	t.Run("idle timeout", func(t *testing.T) {
		g := newGoldenServer(t, goldenOpts{maxRuns: 1})
		g.srv.cfg().Env.InteractiveIdleTimeout = 200 * time.Millisecond
		chat := g.parkChat()
		chat.until(t, "done", 1)
		chat.drain(t)
		waitSlots(t, g.srv.sem, 0, 0, 0)
	})
	t.Run("its next turn fails", func(t *testing.T) {
		g := newGoldenServer(t, goldenOpts{maxRuns: 1})
		chat := g.parkChat()
		_, runID, _ := chat.ids(t)
		g.post("/v1/runs/"+runID+"/input", `{"text":"FAIL"}`).drain(t)
		chat.drain(t)
		waitSlots(t, g.srv.sem, 0, 0, 0)
	})
}

// A chat restored after a restart lends its slot as a live one does.
func TestResume_ARestoredIdleChatLendsItsSlot(t *testing.T) {
	srv, _, _, run := parkedRunFixture(t, true)
	if n, warns := srv.ResumePausedRuns(context.Background()); n != 1 {
		t.Fatalf("resumed %d, want 1 (warnings: %v)", n, warns)
	}
	waitSlots(t, srv.sem, 0, 0, 1)
	srv.cancelReg.CancelLocalRun(run.AgentID, run.ID, "test")
	waitRunStatus(t, srv.store, run.ID, store.RunCancelled)
	waitSlots(t, srv.sem, 0, 0, 0)
}

// A woken continuation keeps no cluster session lock while it waits for its
// slot: the lock pins a database connection, and a queue of woken chats could
// pin every one the working runs need. It has the lock again for its turn.
func TestHandleMessages_AWokenContinuationHoldsNoClusterLockWhileItWaits(t *testing.T) {
	g := newGoldenServer(t, goldenOpts{maxRuns: 1})
	sid := g.completedSession("term")
	locker := newFakeClusterLocker()
	g.srv.sessionLockPG = locker

	chat := g.post("/v1/sessions/"+sid+"/messages", goldenMsgBody("hi again", `"interactive":true`))
	_, runID, _ := chat.ids(t)
	chat.until(t, "awaiting_input", 1)
	waitSlots(t, g.srv.sem, 0, 0, 1)
	holder := g.post("/v1/runs", goldenRunBody("plain", "HOLD", ""))
	holder.until(t, "text", 1)

	g.post("/v1/runs/"+runID+"/input", `{"text":"HOLD this turn"}`).drain(t)
	chat.until(t, "queued", 1)
	waitSlots(t, g.srv.sem, 1, 1, 0)
	if n := locker.holding(); n != 0 {
		t.Errorf("cluster locks held while the chat waits for a slot = %d, want 0", n)
	}
	g.gate <- struct{}{}
	holder.drain(t)
	chat.until(t, "admitted", 1)
	waitFor(t, "the chat's turn to reach its model", func() bool { _, ok := g.prov.sawCall("HOLD this turn"); return ok })
	if n := locker.holding(); n != 1 {
		t.Errorf("cluster locks held during the turn = %d, want 1", n)
	}
	g.gate <- struct{}{}
	chat.until(t, "awaiting_input", 2)
	waitSlots(t, g.srv.sem, 0, 0, 1)
}

// questionProvider asks one Interruption question, then answers.
type questionProvider struct{ *askingProvider }

func (p questionProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	if _, ok := lastToolResult(req); ok {
		return p.askingProvider.Call(ctx, req)
	}
	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_ask", Name: "Interruption",
		Input: json.RawMessage(`{"op":"ask","kind":"question","question":"go on?"}`)}}
	ch <- providers.Event{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
	close(ch)
	return ch, nil
}

// A run blocked on a question to a person lends its slot until it is answered.
func TestRunInterruption_AQuestionLendsTheRunSlot(t *testing.T) {
	srv, ts, prov, st := interruptionServer(t)
	srv.providers = &stubResolver{p: questionProvider{prov}}
	ended := make(chan string, 1)
	go func() { ended <- postRunToEnd(t, ts, "/v1/runs", goldenRunBody("asker", "hi", `"agent_id":"a_ask"`)) }()
	waitSlots(t, srv.sem, 0, 0, 1)

	var pending []store.InterruptRow
	waitFor(t, "the question to be stored", func() bool {
		run, err := st.GetRunByAgentID(context.Background(), "a_ask")
		if err != nil {
			return false
		}
		pending, err = st.InterruptListByRun(context.Background(), run.ID, store.InterruptStatusPending)
		return err == nil && len(pending) == 1
	})
	resp := postStream(t, ts.URL+"/v1/runs/"+pending[0].RunID+"/interrupts/"+pending[0].InterruptID+"/resolve", `{"answer":"yes"}`)
	resp.Body.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the answered run did not end")
	}
	if got := prov.waitResult(t, 0); got == "" {
		t.Error("the model was not handed the answer")
	}
	waitSlots(t, srv.sem, 0, 0, 0)
}

// A chat's slot is the run's, not its client's: with the client gone it is
// still lent while the chat waits and taken back for each turn, so the turn
// counts as the work it is, and its readers are not told it queued when a slot
// was free. For a fresh chat and for a continuation.
func TestInteractiveRun_KeepsItsRunSlotAfterItsClientLeaves(t *testing.T) {
	for name, start := range map[string]func(*goldenServer) *goldenResp{
		"fresh": func(g *goldenServer) *goldenResp {
			return g.post("/v1/runs", goldenRunBody("term", "hi", `"interactive":true`))
		},
		"continuation": func(g *goldenServer) *goldenResp {
			sid := g.completedSession("term")
			return g.post("/v1/sessions/"+sid+"/messages", goldenMsgBody("hi again", `"interactive":true`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoldenServer(t, goldenOpts{maxRuns: 2})
			r := start(g)
			agentID, runID, sid := r.ids(t)
			g.parkedThenClientGone(t, r)
			waitSlots(t, g.srv.sem, 0, 0, 1)

			g.post("/v1/runs/"+runID+"/input", `{"text":"HOLD this turn"}`).drain(t)
			waitFor(t, "the turn to reach its model", func() bool { _, ok := g.prov.sawCall("HOLD this turn"); return ok })
			waitSlots(t, g.srv.sem, 1, 0, 0)
			g.gate <- struct{}{}
			waitSlots(t, g.srv.sem, 0, 0, 1)

			evs, err := g.st.GetTranscript(context.Background(), sid)
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range evs {
				if ev.Type == string(providers.EventQueued) || ev.Type == string(providers.EventAdmitted) {
					t.Errorf("the transcript has a %s event: a slot was free", ev.Type)
				}
			}
			g.post("/v1/agents/"+agentID+"/cancel", "").drain(t)
			waitRunStatus(t, g.st, runID, store.RunCancelled)
			waitSlots(t, g.srv.sem, 0, 0, 0)
		})
	}
}

// What computes under a waiting run's slot: a resident sub-agent, and a program
// bound to the run with a model budget. An agent that only may bind one does
// not count.
func TestSlotInUse_ReadsTheRunsResidentsAndLiveBindings(t *testing.T) {
	h := newAppHarness(t)
	h.defApp.ModelBudget = &config.AppModelBudget{Tokens: 1000}
	ctx := tools.UpdateRunPolicy(h.runCtx, func(p *tools.RunPolicy) {
		app := appGrant()
		app.ModelBudget = &config.AppModelBudget{Tokens: 1000}
		p.Workspace.App = app
	})
	s := &Server{appRuns: h.r, residentReg: newResidentRegistry()}
	if s.slotInUse(ctx) {
		t.Error("in use with nothing bound")
	}
	h.bind(t) // the harness's run holds a grant with no budget
	if s.slotInUse(ctx) {
		t.Error("in use for a program that may not call models")
	}
	h.done()
	h.done = h.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{h.path})})
	h.bind(t)
	if !s.slotInUse(ctx) {
		t.Error("not in use with a program bound that may call models")
	}
	h.enabled.Store(false)
	if s.slotInUse(ctx) {
		t.Error("in use with workspace programs switched off")
	}
	s.residentReg.add(&residentChild{runID: "r_res", parentAgentID: "a_prog"})
	if !s.slotInUse(ctx) {
		t.Error("not in use with a resident sub-agent open")
	}
}

// A run that has its slot again but not its session's cluster lock does not
// compute: an interactive run's turn is stopped as it is armed, and a run with
// no turn to stop is cancelled. It keeps trying for its patience first.
func TestReleaseSessionWhileParked_ASlotWaitThatCannotRetakeTheLockStopsTheTurn(t *testing.T) {
	setup := func(interactive bool, patience time.Duration) (*loop.RunOptions, *fakeClusterLocker, *string) {
		locker := newFakeClusterLocker()
		hold := &sessionHold{cluster: locker, id: "s_1", local: func() {}}
		if !hold.reacquire() {
			t.Fatal("could not take the lock")
		}
		opts := &loop.RunOptions{Interactive: interactive, OnEvent: func(providers.Event) {}}
		cancelled := new(string)
		(&Server{}).releaseSessionWhileParked(opts, &parkLock{hold: hold, sessionID: "s_1", slotPatience: patience},
			context.Background(), false, func(reason string) { *cancelled = reason })
		return opts, locker, cancelled
	}
	busy := "another request is in flight"

	opts, locker, cancelled := setup(true, 0)
	opts.OnSlotIdle(true)
	release, ok := locker.TryLock(context.Background(), "s_1")
	if !ok {
		t.Fatal("the lock is still held while the run has no slot")
	}
	opts.OnSlotIdle(false)
	turn, stop := context.WithCancelCause(context.Background())
	opts.ArmTurnCancel(stop)()
	if cause := context.Cause(turn); !errors.Is(cause, loop.ErrTurnCancelled) || !strings.Contains(cause.Error(), busy) {
		t.Errorf("the interactive run's turn: cause %v, want it stopped as busy", cause)
	}
	if *cancelled != "" {
		t.Errorf("the interactive run was cancelled: %s", *cancelled)
	}
	release()

	opts, locker, cancelled = setup(false, 0)
	opts.OnSlotIdle(true)
	release, _ = locker.TryLock(context.Background(), "s_1")
	opts.OnSlotIdle(false)
	if !strings.Contains(*cancelled, busy) {
		t.Errorf("the run that is not interactive: cancelled with %q, want the busy reason", *cancelled)
	}
	release()

	// Held for longer than resumeBackoff, then let go: the answered run goes on.
	opts, locker, cancelled = setup(false, 20*time.Second)
	opts.OnSlotIdle(true)
	release, _ = locker.TryLock(context.Background(), "s_1")
	time.AfterFunc(2500*time.Millisecond, release)
	opts.OnSlotIdle(false)
	if *cancelled != "" || locker.holding() != 1 {
		t.Errorf("cancelled %q with %d locks held, want the run to have its lock back", *cancelled, locker.holding())
	}
}

// A program's first model call may arrive when its run waits for a person and
// has lent its slot. It does not compute without one: it takes the slot back
// when one is free, and is refused, to try again, when none is. While it may
// call models the slot stays the run's. A call that needs no model runs as ever.
func TestCallApp_AModelCallAfterTheRunParkedNeedsTheRunSlot(t *testing.T) {
	h := newAppHarness(t)
	h.done()
	decision := &appFakeTool{name: "Decision"}
	grant := &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}, "Decision": {"call"}},
		Scopes: []string{"tenant"}, RatePerS: 100, ModelBudget: &config.AppModelBudget{Tokens: 100000}}
	h.defApp = grant

	sem := concurrency.New(1, 8, 0)
	rs := &concurrency.RunSlot{}
	end, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "u1", Slot: rs})
	if err != nil {
		t.Fatal(err)
	}
	ctx := concurrency.WithRunSlot(tools.UpdateRunPolicy(h.runCtx, func(p *tools.RunPolicy) {
		p.Tools = []string{"Workspace", "Path", "Decision"}
		p.Workspace.App = grant
	}), rs)
	h.done = h.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{h.path, decision})})
	s := &Server{appRuns: h.r, residentReg: newResidentRegistry()}
	inUse := func() bool { return s.slotInUse(ctx) }

	// Parked before any program was bound: an idle chat of such an agent
	// blocks nobody.
	if !rs.LendParkedUnless(inUse) {
		t.Fatal("the run keeps its slot with no program bound")
	}
	endOther, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "bob", Reject: true})
	if err != nil {
		t.Fatalf("another run beside the idle chat: %v", err)
	}
	k := h.bind(t)
	decide := func() tools.Result {
		return h.r.call(context.Background(), k, "Decision", json.RawMessage(`{}`))
	}
	wantAppCode(t, "a model call with every slot taken", decide(), AppRateLimited)
	if n := decision.ran.Load(); n != 0 {
		t.Errorf("the refused call ran its tool %d times", n)
	}
	if r := h.call(k, appLs); r.IsError {
		t.Errorf("a call that needs no model: %s", r.Text)
	}

	endOther()
	if r := decide(); r.IsError {
		t.Fatalf("a model call with a slot free: %s", r.Text)
	}
	if decision.ran.Load() != 1 {
		t.Error("the call did not reach its tool")
	}
	waitSlots(t, sem, 1, 0, 0)
	if rs.LendParkedUnless(inUse) {
		t.Error("lent again with a program bound that may call models")
	}
	// Its binding gone, the run lends again, but not under a running call.
	e, _ := h.r.live("run_p")
	letGo, refusal := e.holdSlot()
	if refusal != nil {
		t.Fatal(refusal)
	}
	e.end(k.Gen)
	if rs.LendParkedUnless(inUse) {
		t.Error("lent while a model call of an ended binding still runs")
	}
	letGo()
	if !rs.LendParkedUnless(inUse) {
		t.Error("not lent once nothing may call models")
	}
	end()
	waitSlots(t, sem, 0, 0, 0)
}
