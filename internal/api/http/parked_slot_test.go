package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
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
	t.Run("its next turn panics", func(t *testing.T) {
		g := newGoldenServer(t, goldenOpts{maxRuns: 1})
		chat := g.parkChat()
		_, runID, _ := chat.ids(t)
		waitSlots(t, g.srv.sem, 0, 0, 1)
		g.post("/v1/runs/"+runID+"/input", `{"text":"PANIC"}`).drain(t)
		waitRunStatus(t, g.st, runID, store.RunFailed)
		waitSlots(t, g.srv.sem, 0, 0, 0)
	})
	t.Run("refused once it had a slot", func(t *testing.T) {
		g := newGoldenServer(t, goldenOpts{maxRuns: 1})
		// Known to the cancel registry only, so the run finds its agent_id
		// taken after it was admitted.
		if _, err := g.srv.cancelReg.Register(cancel.Entry{AgentID: "a_taken", RunID: "r_other"}, func(error) {}); err != nil {
			t.Fatal(err)
		}
		r := g.post("/v1/runs", goldenRunBody("term", "hi", `"interactive":true,"agent_id":"a_taken"`))
		r.drain(t)
		if r.status != http.StatusConflict {
			t.Fatalf("a run on a taken agent_id: %d %s, want 409", r.status, r.body)
		}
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

// A run started here keeps its slot while it is parked with such work: the loop
// asks slotInUse.
func TestRunLoop_AParkedRunWithAResidentKeepsItsSlot(t *testing.T) {
	for name, tc := range map[string]struct {
		resident     bool
		active, lent int
	}{"with a resident": {true, 1, 0}, "without": {false, 0, 1}} {
		t.Run(name, func(t *testing.T) {
			s := &Server{residentReg: newResidentRegistry()}
			if tc.resident {
				s.residentReg.add(&residentChild{runID: "r_res", parentAgentID: "a_1"})
			}
			sem := concurrency.New(1, 8, 0)
			rs := &concurrency.RunSlot{}
			release, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "u1", Slot: rs})
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx, stop := context.WithCancel(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_1", UserID: "u1"}))
			ctx = concurrency.WithRunSlot(tools.WithRunID(ctx, "r_1"), rs)
			parked, ended := make(chan struct{}, 4), make(chan struct{})
			go func() {
				defer close(ended)
				_, _ = s.runLoop(ctx, loop.RunOptions{Provider: &goldenProvider{}, Model: "stub-model", Segments: oneUserSeg("hi"),
					Interactive: true, SteerQueue: make(chan steer.Message, 1), OnEvent: func(ev providers.Event) {
						if ev.Type == providers.EventAwaitingInput {
							parked <- struct{}{}
						}
					}})
			}()
			defer func() { stop(); <-ended }()
			select {
			case <-parked:
			case <-time.After(5 * time.Second):
				t.Fatal("the run did not park")
			}
			time.Sleep(50 * time.Millisecond) // the lend follows the event
			waitSlots(t, sem, tc.active, 0, tc.lent)
		})
	}
}

// ctxLocker records each try's deadline, and blocks every try until its ctx
// ends while block is set: a database whose pool is exhausted.
type ctxLocker struct {
	*fakeClusterLocker
	block     atomic.Bool
	tries     atomic.Int32
	unbounded atomic.Int32
}

func (l *ctxLocker) TryLock(ctx context.Context, id string) (func(), bool) {
	l.tries.Add(1)
	if d, ok := ctx.Deadline(); !ok || time.Until(d) > lockTryTimeout {
		l.unbounded.Add(1)
	}
	if l.block.Load() {
		<-ctx.Done()
		return nil, false
	}
	return l.fakeClusterLocker.TryLock(ctx, id)
}

// A run that has its slot again but not its session's cluster lock does not
// compute: an interactive run's turn is stopped, and a run with no turn to stop
// is cancelled. It keeps trying for its patience first, a turn an operator's
// message started for less, and every try is bounded and ends with the run or
// its turn.
func TestReleaseSessionWhileParked_ARunThatCannotRetakeItsLockDoesNotGoOn(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		setup := func(interactive bool, patience time.Duration) (*loop.RunOptions, *ctxLocker, *string) {
			locker := &ctxLocker{fakeClusterLocker: newFakeClusterLocker()}
			hold := &sessionHold{cluster: locker, id: "s_1", local: func() {}}
			if !hold.reacquire(context.Background()) {
				t.Fatal("could not take the lock")
			}
			locker.unbounded.Store(0)
			opts := &loop.RunOptions{Interactive: interactive, OnEvent: func(providers.Event) {}}
			cancelled := new(string)
			(&Server{}).releaseSessionWhileParked(opts, &parkLock{hold: hold, sessionID: "s_1", slotPatience: patience},
				context.Background(), false, func(reason string) { *cancelled = reason })
			if opts.OnSlotBack() != nil {
				t.Error("a run that holds its lock is told to take it back")
			}
			opts.OnSlotIdle()
			if locker.holding() != 0 {
				t.Fatal("the lock is still held while the run has no slot")
			}
			return opts, locker, cancelled
		}
		held := func(l *ctxLocker) func() {
			release, _ := l.fakeClusterLocker.TryLock(context.Background(), "s_1") // another replica's
			return release
		}
		busy := "another request is in flight"

		opts, locker, cancelled := setup(true, 0)
		release := held(locker)
		if err := opts.OnSlotBack()(context.Background()); !errors.Is(err, loop.ErrTurnCancelled) || !strings.Contains(err.Error(), busy) {
			t.Errorf("the interactive run's turn: %v, want it stopped as busy", err)
		}
		if *cancelled != "" {
			t.Errorf("the interactive run was cancelled: %s", *cancelled)
		}
		if n := locker.unbounded.Load(); n != 0 {
			t.Errorf("%d tries with no bound", n)
		}
		release()

		opts, locker, cancelled = setup(false, 0)
		release = held(locker)
		if err := opts.OnSlotBack()(context.Background()); err == nil || !strings.Contains(*cancelled, busy) {
			t.Errorf("the run that is not interactive: %v, cancelled with %q, want the busy reason", err, *cancelled)
		}
		release()

		// Held for longer than resumeBackoff, then let go: the answered run goes on.
		opts, locker, cancelled = setup(false, 20*time.Second)
		time.AfterFunc(2500*time.Millisecond, held(locker))
		if err := opts.OnSlotBack()(context.Background()); err != nil || *cancelled != "" || locker.holding() != 1 {
			t.Errorf("%v, cancelled %q with %d locks held, want the run to have its lock back", err, *cancelled, locker.holding())
		}

		// An operator's turn does not wait out the long patience.
		opts, locker, _ = setup(true, time.Hour)
		release = held(locker)
		opts.OnSteer(steer.Message{Text: "go on"})
		answered := make(chan error, 1)
		take := opts.OnSlotBack()
		go func() { answered <- take(context.Background()) }()
		select {
		case err := <-answered:
			if !errors.Is(err, loop.ErrTurnCancelled) {
				t.Errorf("the operator's turn: %v, want it stopped as busy", err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the operator's turn still waits for the lock")
		}
		release()

		// A try that blocks ends with the turn, and does not cancel the run.
		opts, locker, cancelled = setup(false, time.Hour)
		locker.block.Store(true)
		ctx, stop := context.WithCancel(context.Background())
		before := locker.tries.Load()
		take = opts.OnSlotBack()
		go func() { answered <- take(ctx) }()
		waitFor(t, "the lock to be tried", func() bool { return locker.tries.Load() > before })
		stop()
		select {
		case err := <-answered:
			if !errors.Is(err, context.Canceled) || *cancelled != "" {
				t.Errorf("a stopped wait: %v, cancelled %q", err, *cancelled)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("a blocked try outlives the turn it is for")
		}
	})
}

// A manual compaction's summary computes for a parked run that has lent its
// slot: it takes the slot back, or is refused, to be tried again, when none
// comes free.
func TestHandleCompactRun_TheSummaryOfAParkedRunNeedsARunSlot(t *testing.T) {
	srv, prov := compactFixture(t)
	srv.appRuns.slotWait = 50 * time.Millisecond
	sessID, runID := seedConversation(t, srv, false)
	_, dereg := srv.steerReg.Register(steer.Entry{RunID: runID, SessionID: sessID, UserID: "alice"})
	defer dereg()
	srv.steerReg.SetParked(runID, true)
	sem := concurrency.New(1, 8, 0)
	rs := &concurrency.RunSlot{}
	end, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "alice", Slot: rs})
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	ctx := concurrency.WithRunSlot(tools.WithRunID(context.Background(), runID), rs)
	defer srv.appRuns.register(loop.LiveRun{Ctx: ctx, AgentName: "compactor", Dispatcher: tools.NewDispatcher(nil)})()
	rs.LendParked()
	endOther, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "bob", Reject: true})
	if err != nil {
		t.Fatal(err)
	}

	rec := doJSON(t, srv, "POST", "/v1/runs/"+runID+"/compact", `{}`)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "no_run_slot") || rec.Header().Get("Retry-After") == "" {
		t.Errorf("with every slot taken: %d %s, want 429 no_run_slot with Retry-After", rec.Code, rec.Body.String())
	}
	if n := prov.calls.Load(); n != 0 {
		t.Errorf("the refused compaction made %d model calls", n)
	}
	waitSlots(t, sem, 1, 0, 1)
	endOther()
	if rec := doJSON(t, srv, "POST", "/v1/runs/"+runID+"/compact", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("with a slot free: %d %s", rec.Code, rec.Body.String())
	}
	waitSlots(t, sem, 1, 0, 0)
	if !rs.LendParked() {
		t.Error("the slot is still held after the summary")
	}
}

// panicSummaryProvider panics in every call.
type panicSummaryProvider struct{ *scriptedProvider }

func (panicSummaryProvider) Call(context.Context, providers.Request) (<-chan providers.Event, error) {
	panic("driver")
}

// A summary that panics lets go of the parked run's slot: the run lends it again.
func TestCompactRun_ASummaryThatPanicsLetsGoOfTheRunSlot(t *testing.T) {
	srv, prov := compactFixture(t)
	sessID, runID := seedConversation(t, srv, false)
	_, dereg := srv.steerReg.Register(steer.Entry{RunID: runID, SessionID: sessID, UserID: "alice"})
	defer dereg()
	srv.steerReg.SetParked(runID, true)
	srv.providers = &stubResolver{p: panicSummaryProvider{prov}}
	sem := concurrency.New(1, 8, 0)
	rs := &concurrency.RunSlot{}
	end, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "alice", Slot: rs})
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	ctx := concurrency.WithRunSlot(tools.WithRunID(context.Background(), runID), rs)
	defer srv.appRuns.register(loop.LiveRun{Ctx: ctx, AgentName: "compactor", Dispatcher: tools.NewDispatcher(nil)})()
	rs.LendParked()

	func() {
		defer func() {
			if recover() == nil {
				t.Error("the summary did not panic")
			}
		}()
		_, _ = srv.CompactRun(context.Background(), runID)
	}()
	if !rs.LendParked() {
		t.Error("the slot is still held after the summary panicked")
	}
	waitSlots(t, sem, 0, 0, 1)
}

// A program's first model call may arrive when its run waits for a person and
// has lent its slot. It does not compute without one: it takes the slot back,
// and is refused, to try again, when none comes free in time. While it may
// call models the slot stays the run's. A call that needs no model runs as ever.
func TestCallApp_AModelCallAfterTheRunParkedNeedsTheRunSlot(t *testing.T) {
	h, decision, sem, rs, end := newModelCallHarness(t)
	h.r.slotWait = 50 * time.Millisecond
	s := &Server{appRuns: h.r, residentReg: newResidentRegistry()}
	e, _ := h.r.live("run_p")
	inUse := func() bool { return s.slotInUse(e.live.Ctx) }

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
	decide := func() tools.Result { return h.decide(k) }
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
	// Its binding gone, or the switch off, the run lends again, but not under a
	// running call.
	letGo, _, refusal := h.r.holdSlot(context.Background(), e, e.bindings[k.Gen])
	if refusal != nil {
		t.Fatal(refusal)
	}
	h.enabled.Store(false)
	if rs.LendParkedUnless(inUse) {
		t.Error("lent under a running model call with the switch off")
	}
	h.enabled.Store(true)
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

// newModelCallHarness is an appHarness whose run holds the only run slot and may
// call Decision, which needs it.
func newModelCallHarness(t *testing.T) (h *appHarness, decision *appFakeTool, sem *concurrency.Semaphore, rs *concurrency.RunSlot, end func()) {
	t.Helper()
	h = newAppHarness(t)
	h.done()
	decision = &appFakeTool{name: "Decision"}
	grant := &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}, "Decision": {"call"}},
		Scopes: []string{"tenant"}, RatePerS: 100, ModelBudget: &config.AppModelBudget{Tokens: 100000}}
	h.defApp = grant
	sem, rs = concurrency.New(1, 8, 0), &concurrency.RunSlot{}
	end, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "u1", Slot: rs})
	if err != nil {
		t.Fatal(err)
	}
	ctx := concurrency.WithRunSlot(tools.UpdateRunPolicy(h.runCtx, func(p *tools.RunPolicy) {
		p.Tools = []string{"Workspace", "Path", "Decision"}
		p.Workspace.App = grant
	}), rs)
	h.done = h.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{h.path, decision})})
	return h, decision, sem, rs, end
}

func (h *appHarness) decide(k AppBindingKey) tools.Result {
	return h.r.call(context.Background(), k, "Decision", json.RawMessage(`{}`))
}

// Model calls a program makes at once on a run that holds its slot all run.
func TestCallApp_ModelCallsAtOnceOnAWorkingRunAreAllServed(t *testing.T) {
	h, decision, _, _, end := newModelCallHarness(t)
	defer end()
	decision.release = make(chan struct{})
	k := h.bind(t)
	answers := make(chan tools.Result, 3)
	for range 3 {
		go func() { answers <- h.decide(k) }()
	}
	waitFor(t, "every call to reach its tool", func() bool { return decision.ran.Load() == 3 })
	close(decision.release)
	for range 3 {
		if r := <-answers; r.IsError {
			t.Errorf("a call on a working run: %s", r.Text)
		}
	}
}

// A model call that finds the run's slot lent, for a person or for a provider's
// lane, waits for one. The wait ends with the slot, the binding or the run, and
// what was checked before it is checked again after it.
func TestCallApp_AModelCallWaitsForTheRunSlot(t *testing.T) {
	for name, lend := range map[string]func(*concurrency.RunSlot) bool{
		"parked": (*concurrency.RunSlot).LendParked, "lane": (*concurrency.RunSlot).Lend,
	} {
		for ending, tc := range map[string]struct {
			then func(h *appHarness, k AppBindingKey, freeSlot func())
			code string
		}{
			"a slot frees": {func(_ *appHarness, _ AppBindingKey, freeSlot func()) { freeSlot() }, ""},
			"the binding ends": {func(h *appHarness, k AppBindingKey, _ func()) {
				e, _ := h.r.live("run_p")
				e.end(k.Gen)
			}, AppBindingEnded},
			"the run ends":              {func(h *appHarness, _ AppBindingKey, _ func()) { h.done() }, AppRunNotLive},
			"programs are switched off": {func(h *appHarness, _ AppBindingKey, freeSlot func()) { h.enabled.Store(false); freeSlot() }, AppBindingEnded},
			"its surface is shared": {func(h *appHarness, _ AppBindingKey, freeSlot func()) {
				h.shared.Store(true)
				freeSlot()
			}, AppSurfaceShared},
		} {
			t.Run(name+"/"+ending, func(t *testing.T) {
				h, decision, sem, rs, end := newModelCallHarness(t)
				defer end()
				h.r.slotWait = time.Minute
				k := h.bind(t)
				if !lend(rs) {
					t.Fatal("not lent")
				}
				endOther, err := sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "bob", Reject: true})
				if err != nil {
					t.Fatal(err)
				}
				var once sync.Once
				freeSlot := func() { once.Do(endOther) }
				defer freeSlot()
				answer := make(chan tools.Result, 1)
				go func() { answer <- h.decide(k) }()
				waitSlots(t, sem, 1, 1, 0)
				tc.then(h, k, freeSlot)
				var r tools.Result
				select {
				case r = <-answer:
				case <-time.After(5 * time.Second):
					t.Fatal("the call still waits")
				}
				if tc.code != "" {
					wantAppCode(t, "the call", r, tc.code)
				} else if r.IsError || decision.ran.Load() != 1 {
					t.Errorf("the call = %+v, ran %d times", r, decision.ran.Load())
				}
				if tc.code != "" && decision.ran.Load() != 0 {
					t.Error("the refused call ran its tool")
				}
			})
		}
	}
}

// lendingCtx runs onDone at its first Done: holdSlot asks a binding's ctx for
// it after it has begun and before it holds the slot.
type lendingCtx struct {
	context.Context
	once   sync.Once
	onDone func()
}

func (c *lendingCtx) Done() <-chan struct{} {
	c.once.Do(c.onDone)
	return c.Context.Done()
}

// A slot lent in the last moment before a call asks for it makes the call wait
// all the same, and what was checked before that wait is checked again.
func TestCallApp_ASlotLentAsACallAsksForItStillMeansTheGrantIsReadAgain(t *testing.T) {
	h, decision, sem, rs, end := newModelCallHarness(t)
	defer end()
	h.r.slotWait = time.Minute
	k := h.bind(t)
	e, _ := h.r.live("run_p")
	b := e.bindings[k.Gen]
	var freeSlot func()
	b.standing = &lendingCtx{Context: b.standing, onDone: func() {
		if !rs.LendParked() {
			t.Error("not lent")
			return
		}
		var err error
		if freeSlot, err = sem.Admit(context.Background(), concurrency.AdmitRequest{UserID: "bob", Reject: true}); err != nil {
			t.Error(err)
		}
	}}
	answer := make(chan tools.Result, 1)
	go func() { answer <- h.decide(k) }()
	waitSlots(t, sem, 1, 1, 0)
	h.enabled.Store(false)
	freeSlot()
	select {
	case r := <-answer:
		wantAppCode(t, "a call whose switch went off while it waited", r, AppBindingEnded)
	case <-time.After(5 * time.Second):
		t.Fatal("the call still waits")
	}
	if n := decision.ran.Load(); n != 0 {
		t.Errorf("the refused call ran its tool %d times", n)
	}
}
