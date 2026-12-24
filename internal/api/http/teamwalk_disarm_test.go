package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// "Clear all stops" on a canvas is one PUT. A walk already parked at a cleared
// pause goes on and completes; its question is closed, not left for a person
// to answer.
func TestTeamDefRun_ClearingThePauseReleasesAWalkParkedAtIt(t *testing.T) {
	h := newWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "wave", waveTeam)
	h.feed("acme")
	walkID := h.postTeamDef(alicePrincipal,
		`{"op":"run","name":"wave","input":"go","mode":"detach","breakpoints":["wave:before_dispatch"]}`)
	pending := waitPendingInterrupt(t, h.st, walkID)

	r := httptest.NewRequest(http.MethodPut, "/v1/runs/"+walkID+"/breakpoints", strings.NewReader(`{"breakpoints":[]}`))
	r.SetPathValue("run_id", walkID)
	r = r.WithContext(alicePrincipal(authz.WithMode(r.Context(), authz.ModeCompat)))
	rr := httptest.NewRecorder()
	h.srv.handlePutRunBreakpoints(rr, r)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT breakpoints = %d %s", rr.Code, rr.Body.String())
	}

	awaitWalkEnd(t, h.st, walkID)
	run, err := h.st.GetRun(context.Background(), walkID)
	if err != nil || run.Status != store.RunCompleted {
		t.Fatalf("walk = %s (%s) %v, want completed", run.Status, run.ErrorMsg, err)
	}
	row, err := h.st.InterruptGet(context.Background(), pending.InterruptID)
	if err != nil || row.Status == store.InterruptStatusPending {
		t.Errorf("the pause's question is %q (%v), want closed", row.Status, err)
	}
}
