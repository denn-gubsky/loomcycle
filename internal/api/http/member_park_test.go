package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/breakpoints"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// parkedMember is a walk's member whose answers wait for the test (gate), so
// a test can take hold of it while it works.
type parkedMember struct {
	*reviewHarness
	runID string
	done  chan memberEnd
	stop  context.CancelFunc // ends the walk's ctx
	mu    sync.Mutex
	holds []bool // what the state's clock was told
}

type memberEnd struct {
	res teamrun.SpawnResult
	err error
}

func startWorkingMember(t *testing.T, armed ...string) *parkedMember {
	t.Helper()
	h := newReviewHarness(t)
	h.prov.gate = make(chan struct{})
	walkRunID, set := walkUnderReview(t, h, armed...)
	m := &parkedMember{reviewHarness: h, done: make(chan memberEnd, 1)}
	ctx, cancel := context.WithCancel(authz.WithMode(context.Background(), authz.ModeCompat))
	m.stop = cancel
	t.Cleanup(cancel)
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "u1"})
	ctx = tools.WithRunID(ctx, walkRunID)
	ctx = store.WithWalkTask(ctx, store.WalkTask{WalkID: walkRunID, State: "draft", Visit: 1})
	ctx = teamrun.WithReviewArming(ctx, func(context.Context) bool { return set.Armed("draft", breakpoints.Review) })
	ctx = teamrun.WithClock(ctx, func(held bool) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.holds = append(m.holds, held)
	})
	go func() {
		res, err := h.srv.runTeamMember(ctx, "writer", teamrun.Prompt{Input: "write the plan"}, "")
		m.done <- memberEnd{res, err}
	}()
	m.waitCalls(1)
	runs, err := h.st.ListActiveRunsByUser(context.Background(), "", "u1", store.RunRunning)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.ID != walkRunID {
			m.runID = r.ID
		}
	}
	return m
}

func (m *parkedMember) waitCalls(n int) {
	m.t.Helper()
	waitFor(m.t, "the member's model call", func() bool { return len(m.prov.seen()) >= n })
}

func (m *parkedMember) post(path, body string, want int) string {
	m.t.Helper()
	resp, err := m.ts.Client().Post(m.ts.URL+"/v1/runs/"+m.runID+path, "application/json", strings.NewReader(body))
	if err != nil {
		m.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		m.t.Fatalf("POST %s %s = %d %s, want %d", path, body, resp.StatusCode, b, want)
	}
	return string(b)
}

func (m *parkedMember) waitState(want string) {
	m.t.Helper()
	waitFor(m.t, "awaited_state "+want, func() bool {
		state, _ := awaited.ForRun(context.Background(), m.st, m.runID)
		return state == want
	})
}

func (m *parkedMember) end() memberEnd {
	m.t.Helper()
	select {
	case e := <-m.done:
		return e
	case <-time.After(5 * time.Second):
		m.t.Fatal("the member never returned to its walk")
	}
	return memberEnd{}
}

// stillThere fails if the member returned to its walk.
func (m *parkedMember) stillThere() {
	m.t.Helper()
	select {
	case e := <-m.done:
		m.t.Fatalf("the member returned to its walk: %+v", e)
	case <-time.After(150 * time.Millisecond):
	}
}

// Retuned to interactive while it works, a member parks at the end of its turn,
// answers what it is sent, and goes back to its walk with its last answer only
// when it is released. The state's clock is stopped while it is parked.
func TestMemberPark_ParksAnswersAndIsReleased(t *testing.T) {
	m := startWorkingMember(t)
	m.post("/retune", `{"interactive":true}`, http.StatusOK)
	m.prov.gate <- struct{}{}
	m.waitState(awaited.Input)
	m.stillThere()

	m.post("/input", `{"text":"shorter"}`, http.StatusOK)
	m.waitCalls(2)
	m.prov.gate <- struct{}{}
	m.waitState(awaited.Input)
	m.stillThere()

	m.post("/retune", `{"interactive":false}`, http.StatusOK)
	e := m.end()
	if e.err != nil || e.res.Status != string(store.RunCompleted) || !strings.HasSuffix(e.res.Output, "answer 2") {
		t.Errorf("member = %+v, %v; want completed on its second answer", e.res, e.err)
	}
	if got := m.prov.seen(); len(got) != 2 || !strings.Contains(got[1], "shorter") {
		t.Errorf("model calls = %q, want the message in the second and no third", got)
	}
	run, err := m.st.GetRun(context.Background(), m.runID)
	if err != nil || run.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q (%v), want end_turn: a person released it", run.StopReason, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.holds) != 4 || !m.holds[0] || m.holds[1] || !m.holds[2] || m.holds[3] {
		t.Errorf("clock was told %v, want stopped and restarted for each of the two parks", m.holds)
	}
}

// A park with a deadline that gets no message ends by itself on the last
// answer, and its record says nobody released it.
func TestMemberPark_DeadlineFinishesOnTheLastAnswer(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		m := startWorkingMember(t)
		m.post("/retune", `{"interactive":true,"interactive_ttl_seconds":1}`, http.StatusOK)
		m.prov.gate <- struct{}{}
		m.waitState(awaited.Input)
		ev, err := m.st.GetLastEventOfTypes(context.Background(), m.runID, []string{string(providers.EventAwaitingInput)})
		if err != nil {
			t.Fatal(err)
		}
		var p providers.Event
		if err := json.Unmarshal(ev.Payload, &p); err != nil || p.AwaitingInput == nil {
			t.Fatalf("awaiting_input payload %s: %v", ev.Payload, err)
		}
		if _, err := time.Parse(time.RFC3339, p.AwaitingInput.ExpiresAt); err != nil {
			t.Errorf("expires_at = %q, want when the park ends", p.AwaitingInput.ExpiresAt)
		}
		if h := holdAfter(runHold{}, p); h.expiresAt != p.AwaitingInput.ExpiresAt {
			t.Errorf("the run-state frame says %q, want %q", h.expiresAt, p.AwaitingInput.ExpiresAt)
		}
		e := m.end()
		if e.err != nil || e.res.Status != string(store.RunCompleted) || !strings.HasSuffix(e.res.Output, "answer 1") {
			t.Errorf("member = %+v, %v; want completed on its answer", e.res, e.err)
		}
		if run, _ := m.st.GetRun(context.Background(), m.runID); run.StopReason != "idle_timeout" {
			t.Errorf("stop_reason = %q, want idle_timeout", run.StopReason)
		}
	})
}

// Stopped in the middle of a turn and then released, a member has no finished
// answer. It goes on with its task instead of handing its walk a cut one.
func TestMemberPark_AStoppedTurnIsResumedOnRelease(t *testing.T) {
	m := startWorkingMember(t)
	// Nobody has taken hold of it: stopping its turn would not park it.
	m.post("/cancel", `{}`, http.StatusConflict)
	if m.srv.stopParksRun(m.runID) {
		t.Error("a shutdown would stop the turn of a member that does not park")
	}
	m.post("/retune", `{"interactive":true}`, http.StatusOK)
	m.post("/cancel", `{}`, http.StatusOK)
	m.waitState(awaited.Input)
	m.stillThere()

	m.post("/retune", `{"interactive":false}`, http.StatusOK)
	m.waitCalls(2)
	m.prov.gate <- struct{}{}
	e := m.end()
	if e.err != nil || e.res.Status != string(store.RunCompleted) || !strings.HasSuffix(e.res.Output, "answer 2") {
		t.Errorf("member = %+v, %v; want completed on the answer it went on to give", e.res, e.err)
	}
	if got := m.prov.seen(); !strings.Contains(got[1], "Go on with your task") {
		t.Errorf("the resumed turn was asked %q", got[1])
	}
}

// A member that is parked when it, or its whole walk, is cancelled did not
// finish: neither its walk nor its record may take the answer it had given for
// a finished one.
func TestMemberPark_CancelledWhileParkedIsNotACompletion(t *testing.T) {
	for name, cancel := range map[string]func(t *testing.T, m *parkedMember){
		"the member": func(t *testing.T, m *parkedMember) {
			run, err := m.st.GetRun(context.Background(), m.runID)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := m.ts.Client().Post(m.ts.URL+"/v1/agents/"+run.AgentID+"/cancel", "application/json", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		},
		"its walk": func(_ *testing.T, m *parkedMember) { m.stop() },
	} {
		t.Run(name, func(t *testing.T) {
			m := startWorkingMember(t)
			m.post("/retune", `{"interactive":true}`, http.StatusOK)
			m.prov.gate <- struct{}{}
			m.waitState(awaited.Input)
			cancel(t, m)
			e := m.end()
			if e.err == nil || e.res.Status != string(store.RunCancelled) {
				t.Errorf("member = %+v, %v; want cancelled, with an error", e.res, e.err)
			}
			if run, _ := m.st.GetRun(context.Background(), m.runID); run.Status != store.RunCancelled {
				t.Errorf("recorded %s, want cancelled", run.Status)
			}
		})
	}
}

// Parking does not skip a verdict: under an armed state each answer is held,
// and the member parks once it is approved.
func TestMemberPark_EachAnswerIsStillReviewed(t *testing.T) {
	m := startWorkingMember(t, "draft:review")
	m.post("/retune", `{"interactive":true}`, http.StatusOK)
	for call, text := range []string{"", "shorter"} {
		if text != "" {
			m.post("/input", `{"text":"`+text+`"}`, http.StatusOK)
			m.waitCalls(call + 1)
		}
		m.prov.gate <- struct{}{}
		m.waitState(awaited.Review)
		m.post("/review", `{"decision":"approve"}`, http.StatusOK)
		m.waitState(awaited.Input)
	}
	m.post("/retune", `{"interactive":false}`, http.StatusOK)
	if e := m.end(); e.err != nil || !strings.HasSuffix(e.res.Output, "answer 2") {
		t.Errorf("member = %+v, %v; want its approved second answer", e.res, e.err)
	}
}

// The deadline is a member's alone, and one that cannot be kept is refused. A
// caller locked out of interactive is locked out of it too.
func TestRetune_ParkDeadlineIsAMembers(t *testing.T) {
	ttl := 1
	if got := (&runOverridesWire{InteractiveTTLSeconds: &ttl}).lockedAs(); len(got) != 1 || got[0] != "interactive" {
		t.Errorf("an override lock sees the deadline as %v, want interactive", got)
	}
	m := startWorkingMember(t)
	m.post("/retune", `{"interactive_ttl_seconds":-1}`, http.StatusBadRequest)
	m.post("/retune", `{"interactive_ttl_seconds":9223372036854775807}`, http.StatusBadRequest)

	close(m.prov.gate)
	runID, _, _, stop := m.start(`{"agent":"writer","interactive":true,"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`)
	defer stop()
	m.runID = runID
	m.waitState(awaited.Input) // the run id is sent before the run can be retuned
	if body := m.post("/retune", `{"interactive_ttl_seconds":60}`, http.StatusBadRequest); !strings.Contains(body, "team walk") {
		t.Errorf("refusal = %s, want it to say whose setting it is", body)
	}
}
