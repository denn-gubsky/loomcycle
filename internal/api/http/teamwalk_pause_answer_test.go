package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func (h *walkHarness) postResolve(runID, interruptID, body string) (int, string) {
	h.t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(body))
	r = r.WithContext(alicePrincipal(r.Context()))
	r.SetPathValue("run_id", runID)
	r.SetPathValue("interrupt_id", interruptID)
	rr := httptest.NewRecorder()
	h.srv.handleResolveInterrupt(rr, r)
	return rr.Code, rr.Body.String()
}

// TestTeamDefRun_ABreakpointIsAnsweredWithATypedAction: a paused wave says as
// data what it holds, a typed answer it does not take leaves it paused, and one
// it takes is followed.
func TestTeamDefRun_ABreakpointIsAnsweredWithATypedAction(t *testing.T) {
	h := newWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "wave", waveTeam)
	h.feed("acme")
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"wave","input":"go","mode":"detach","breakpoints":["wave:before_dispatch"]}`)
	row := waitPendingInterrupt(t, h.st, walkID)

	p := row.WalkPause
	if p == nil || p.Type != store.WalkPauseBreakpoint || p.Team != "wave" || p.State != "wave" || p.StateVisit != 1 ||
		p.WaveID == "" || p.WaveSize != 1 || p.Pending != 1 || len(p.Prompts) != 1 ||
		p.Prompts[0].Agent != "writer" || countJSON(t, p.Prompts[0].Message, `{"task":"write"}`) != 1 {
		b, _ := json.Marshal(p)
		t.Fatalf("walk_pause = %s, want the wave's one pending prompt", b)
	}

	for _, bad := range []string{
		`{"action":"release","count":2}`, `{"action":"release"}`, `{"action":"reroute","state":"done"}`,
		`{"action":"go"}`, `{"action":"continue","answer":"abort"}`, `{"action":"abort","disposition":"declined"}`,
	} {
		if code, body := h.postResolve(walkID, row.InterruptID, bad); code < 400 || code >= 500 {
			t.Errorf("%s: %d %s, want it refused", bad, code, body)
		}
		if got, _ := h.st.InterruptGet(context.Background(), row.InterruptID); got.Status != store.InterruptStatusPending {
			t.Fatalf("%s left the pause %s, want it still pending", bad, got.Status)
		}
	}
	if code, body := h.postResolve(walkID, row.InterruptID, `{"action":"release","count":1}`); code != http.StatusOK {
		t.Fatalf("release: %d %s", code, body)
	}
	waitRunEnded(t, h.st, walkID)
	if run, _ := h.st.GetRun(context.Background(), walkID); run.Status != store.RunCompleted {
		t.Errorf("walk ended %s, want completed", run.Status)
	}
}

// TestTeamDefRun_AnIterationCapIsReroutedWithATypedAction does it for the cap,
// over the MCP surface's resolve.
func TestTeamDefRun_AnIterationCapIsReroutedWithATypedAction(t *testing.T) {
	h := newWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "loop", loopTeam)
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"loop","input":"go","interrupt_on_cap":true,"mode":"detach"}`)
	row := waitPendingInterrupt(t, h.st, walkID)
	p := row.WalkPause
	if p == nil || p.Type != store.WalkPauseIterationCap || p.State != "a" || p.MaxIterations != 1 || strings.Join(p.RerouteTo, ",") != "a,b" {
		b, _ := json.Marshal(p)
		t.Fatalf("walk_pause = %s, want state a at its cap of 1", b)
	}
	resolve := func(act connector.InterruptAction) error {
		_, err := h.srv.InterruptionResolve(alicePrincipal(context.Background()), connector.InterruptionResolveRequest{
			RunID: walkID, InterruptID: row.InterruptID, InterruptAction: act})
		return err
	}
	if err := resolve(connector.InterruptAction{Action: "reroute", State: "nope"}); err == nil {
		t.Error("a reroute to an unknown state was accepted")
	}
	if err := resolve(connector.InterruptAction{Action: "reroute", State: "b"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.st.InterruptGet(context.Background(), row.InterruptID); got.Answer != "reroute:b" {
		t.Errorf("stored answer = %q, want reroute:b", got.Answer)
	}
	// b leads back to a, whose cap asks again: end the walk there.
	second := waitPendingInterrupt(t, h.st, walkID)
	if code, body := h.postResolve(walkID, second.InterruptID, `{"action":"abort"}`); code != http.StatusOK {
		t.Fatalf("abort: %d %s", code, body)
	}
	waitRunEnded(t, h.st, walkID)
}

// TestTeamDefRun_AUsedUpTransitionAsksThenEndsWithItsOwnStatus: the question
// names the transition as data, continue takes it once more, and abort ends the
// walk; without interrupt_on_cap the walk answers transition_cap.
func TestTeamDefRun_AUsedUpTransitionAsksThenEndsWithItsOwnStatus(t *testing.T) {
	h := newWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "limited", `{"entry":"a","states":[`+
		`{"state":"a","handler":{"kind":"agent","agent":"writer"}},{"state":"b","handler":{"kind":"agent","agent":"writer"}}],`+
		`"transitions":[{"from":"a","to":"b","on":"success"},{"from":"b","to":"a","on":"success","max_takes":1}]}`)
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"limited","input":"go","interrupt_on_cap":true,"mode":"detach"}`)
	members := func() int {
		runs, err := h.st.ListRunsByParentRunID(context.Background(), walkID)
		if err != nil {
			t.Fatal(err)
		}
		return len(runs)
	}
	for i, action := range []string{"continue", "abort"} {
		row := waitPendingInterrupt(t, h.st, walkID)
		p := row.WalkPause
		if p == nil || p.Type != store.WalkPauseTransitionCap || p.State != "b" || p.To != "a" || p.Transition != "success" ||
			p.MaxTakes != 1 || p.MaxIterations != 0 || strings.Join(p.RerouteTo, ",") != "a,b" {
			b, _ := json.Marshal(p)
			t.Fatalf("ask %d: walk_pause = %s, want b's transition to a used up at 1", i, b)
		}
		if n := members(); n != 4+2*i {
			t.Errorf("ask %d: %d members, want %d", i, n, 4+2*i)
		}
		if code, body := h.postResolve(walkID, row.InterruptID, `{"action":"`+action+`"}`); code != http.StatusOK {
			t.Fatalf("%s: %d %s", action, code, body)
		}
	}
	waitRunEnded(t, h.st, walkID)
}

// TestTeamDefRun_AWalkStopsBeforeItsSecondAgentState: armed on an agent state,
// the pause comes with no run of that state made; a release is refused, in
// words too, and continue starts it.
func TestTeamDefRun_AWalkStopsBeforeItsSecondAgentState(t *testing.T) {
	h := newWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "two", `{"entry":"a","states":[`+
		`{"state":"a","handler":{"kind":"agent","agent":"writer"}},{"state":"b","handler":{"kind":"agent","agent":"writer"}},`+
		`{"state":"done","handler":{"kind":"terminal"}}],`+
		`"transitions":[{"from":"a","to":"b","on":"success"},{"from":"b","to":"done","on":"success"}]}`)
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"two","input":"go","mode":"detach","breakpoints":["b"]}`)
	row := waitPendingInterrupt(t, h.st, walkID)
	members := func() int {
		runs, err := h.st.ListRunsByParentRunID(context.Background(), walkID)
		if err != nil {
			t.Fatal(err)
		}
		return len(runs)
	}
	if n := members(); n != 1 {
		t.Errorf("%d members at the pause, want only the first state's", n)
	}
	p := row.WalkPause
	if p == nil || p.State != "b" || p.WaveID != "" || p.Pending != 1 || strings.Join(p.Answers, ",") != "continue,abort" || len(p.Prompts) != 1 {
		b, _ := json.Marshal(p)
		t.Fatalf("walk_pause = %s, want state b's one run, answers continue and abort", b)
	}
	for _, bad := range []string{`{"action":"release","count":1}`, `{"answer":"release:1"}`} {
		if code, body := h.postResolve(walkID, row.InterruptID, bad); code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s, want 422", bad, code, body)
		}
	}
	if code, body := h.postResolve(walkID, row.InterruptID, `{"action":"continue"}`); code != http.StatusOK {
		t.Fatalf("continue: %d %s", code, body)
	}
	waitRunEnded(t, h.st, walkID)
	if run, _ := h.st.GetRun(context.Background(), walkID); run.Status != store.RunCompleted || members() != 2 {
		t.Errorf("walk ended %s with %d members, want completed with 2", run.Status, members())
	}
}
