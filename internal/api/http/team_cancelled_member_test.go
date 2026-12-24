package http

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A member is reported cancelled on request only when somebody cancelled that
// run. The walk's own cancel and a limit of the run's own record the same
// status, and must not read as a person stopping one member.
func TestTeamMember_CancelRequestedIsOnlyTheMembersOwnCancel(t *testing.T) {
	for name, tc := range map[string]struct {
		stop func(t *testing.T, h *reviewHarness, run store.Run, endWalk context.CancelFunc)
		want bool
	}{
		"the member cancelled": {func(t *testing.T, h *reviewHarness, run store.Run, _ context.CancelFunc) {
			resp, err := http.Post(h.ts.URL+"/v1/agents/"+run.AgentID+"/cancel", "application/json", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}, true},
		"the walk cancelled": {func(_ *testing.T, _ *reviewHarness, _ store.Run, endWalk context.CancelFunc) { endWalk() }, false},
		"its own limit": {func(_ *testing.T, h *reviewHarness, run store.Run, _ context.CancelFunc) {
			h.srv.cancelReg.CancelLocalRun(run.AgentID, run.ID, WallLimitReason)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			prov := &gatedAnswerProvider{streaming: make(chan struct{}), release: make(chan struct{})}
			h := newSteerFinishHarness(t, prov)
			ctx, endWalk := context.WithCancel(tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{UserID: "u1"}))
			defer endWalk()
			got := make(chan teamrun.SpawnResult, 1)
			go func() {
				res, _ := h.srv.runTeamMember(ctx, "writer", teamrun.Prompt{Input: "go"}, "")
				got <- res
			}()
			select {
			case <-prov.streaming:
			case <-time.After(5 * time.Second):
				close(prov.release)
				t.Fatal("the member never started")
			}
			runs, err := h.st.ListActiveRunsByUser(context.Background(), "", "u1", store.RunRunning)
			if err != nil || len(runs) != 1 {
				close(prov.release)
				t.Fatalf("active runs = %d, %v", len(runs), err)
			}
			tc.stop(t, h, runs[0], endWalk)
			close(prov.release)
			select {
			case res := <-got:
				if res.CancelRequested != tc.want {
					t.Errorf("member = %+v, want CancelRequested %v", res, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the member never ended")
			}
		})
	}
}
