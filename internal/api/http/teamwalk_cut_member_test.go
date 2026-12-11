package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// A team member whose answer the provider cut at the output limit is a
// cancelled member to its walk, as a member cancelled mid-run is: an error
// naming stop_reason=max_tokens, its status cancelled, what it wrote kept on
// the result. Its own run stays completed/max_tokens.

func TestTeamMember_ACutMemberIsCancelledWithItsPartialAnswerKept(t *testing.T) {
	srv := cutServer(t)
	res, err := srv.runTeamMember(authz.WithMode(context.Background(), authz.ModeCompat), "cutpartial", teamrun.Prompt{Input: "go"}, "")
	var cut *builtin.ChildCutError
	if !errors.As(err, &cut) {
		t.Fatalf("cut member error = %v, want a ChildCutError", err)
	}
	assertCut(t, "cut member error", err.Error(), "")
	if res.Status != string(store.RunCancelled) || res.Output != `{"items":[1,2` || res.RunID == "" {
		t.Errorf("cut member result = %+v, want status cancelled with its partial answer and run id", res)
	}
	run, gerr := srv.store.GetRun(context.Background(), res.RunID)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if run.Status != store.RunCompleted || run.StopReason != "max_tokens" {
		t.Errorf("cut member's run = %s/%s, want completed/max_tokens", run.Status, run.StopReason)
	}

	res, err = srv.runTeamMember(authz.WithMode(context.Background(), authz.ModeCompat), "whole", teamrun.Prompt{Input: "go"}, "")
	if err != nil || res.Output != "whole answer" || res.Status != string(store.RunCompleted) {
		t.Errorf("finished member = %+v, %v; want its answer and no error", res, err)
	}
}

// A walk whose member was cut ends failed with the cut named, as it ends for
// a cancelled member, instead of handing the cut answer to the next state.
func TestTeamWalk_ACutMemberFailsTheWalk(t *testing.T) {
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{
		"cutpartial": {Model: "stub-model", Tools: []string{}, SystemPrompt: "you are cut partial"},
		"whole":      {Model: "stub-model", Tools: []string{}, SystemPrompt: "you are whole"},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "cut-walk.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: cutProvider{}}, []tools.Tool{}, concurrency.New(4, 4, 100*time.Millisecond), st)
	srv.SetTeamDefTool(&builtin.TeamDef{Store: st})
	seedTenantTeam(t, st, "acme", "cut-first", relayTeam("cutpartial", "whole"))
	h := &walkHarness{t: t, srv: srv, st: st}

	r := httptest.NewRequest(http.MethodPost, "/v1/_teamdef", strings.NewReader(`{"op":"run","name":"cut-first","input":"go"}`))
	r.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.handleSubstrateTeamDef(rr, r.WithContext(alicePrincipal(authz.WithMode(r.Context(), authz.ModeCompat))))
	if rr.Code == http.StatusOK || !strings.Contains(rr.Body.String(), "stop_reason=max_tokens") {
		t.Errorf("op=run of a walk with a cut member = %d %s, want its error naming the cut", rr.Code, rr.Body)
	}

	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"cut-first","input":"go","mode":"detach"}`)
	awaitWalkEnd(t, st, walkID)
	got := readWalkRun(t, srv, walkID)
	if got.Status != store.RunFailed || !strings.Contains(got.Error, "stop_reason=max_tokens") {
		t.Errorf("walk with a cut member = %s (%q), want failed naming the cut", got.Status, got.Error)
	}
}
