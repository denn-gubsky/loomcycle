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
		p.Prompts[0].Agent != "writer" || !strings.Contains(p.Prompts[0].Message, `"task":"write"`) {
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
