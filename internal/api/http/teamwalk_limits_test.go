package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// limitedLoopTeam goes a → b → a until b's transition is used up, then ends.
const limitedLoopTeam = `{"entry":"a","states":[` +
	`{"state":"a","handler":{"kind":"agent","agent":"writer"}},{"state":"b","handler":{"kind":"agent","agent":"writer"}},` +
	`{"state":"done","handler":{"kind":"terminal"}}],` +
	`"transitions":[{"from":"a","to":"b","on":"success"},{"from":"b","to":"a","on":"success","max_takes":3,"on_exhausted":"done"}]}`

// TestTeamDefRun_LimitsForOneWalkAreAppliedKeptAndCounted: the start's numbers
// replace the definition's, are on the walk's record, and the walk's run shows
// each state it entered with its counts.
func TestTeamDefRun_LimitsForOneWalkAreAppliedKeptAndCounted(t *testing.T) {
	h := newWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "loop", limitedLoopTeam)
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"loop","input":"go","mode":"detach",`+
		`"limits":{"states":{"a":5},"transitions":[{"from":"b","on":"success","max_takes":1}]}}`)
	waitRunEnded(t, h.st, walkID)
	run, err := h.st.GetRun(context.Background(), walkID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(h.srv.singleRunResponse(context.Background(), run, false))
	if err != nil {
		t.Fatal(err)
	}
	var read struct {
		Status       string                      `json:"status"`
		TeamProgress *providers.TeamProgressInfo `json:"team_progress"`
		Spec         struct {
			Team struct {
				Limits json.RawMessage `json:"limits"`
			} `json:"team"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(got, &read); err != nil {
		t.Fatal(err)
	}
	p := read.TeamProgress
	if read.Status != string(store.RunCompleted) || p == nil || p.State != "done" || p.Limit != "transition" || p.Visit != 0 ||
		len(p.Takes) != 1 || p.Takes[0] != (providers.TeamTakes{From: "b", On: "success", To: "a", Taken: 1, MaxTakes: 1}) {
		t.Errorf("run read = %s, want completed at done, sent there by b's transition used up at 1", got)
	}
	if want := `{"states":{"a":5},"transitions":[{"from":"b","on":"success","max_takes":1}]}`; canonJSON(t, read.Spec.Team.Limits) != canonJSON(t, want) {
		t.Errorf("recorded limits = %s, want %s", read.Spec.Team.Limits, want)
	}
	var rounds []string
	evs, err := h.st.GetRunEventsSince(context.Background(), walkID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Type != string(providers.EventTeamProgress) {
			continue
		}
		var e providers.Event
		if err := json.Unmarshal(ev.Payload, &e); err != nil || e.TeamProgress == nil {
			t.Fatalf("event %s: %v", ev.Payload, err)
		}
		b, _ := json.Marshal([]any{e.TeamProgress.State, e.TeamProgress.Visit, e.TeamProgress.Iteration, e.TeamProgress.IterationLimit, e.TeamProgress.Takes[0].Taken})
		rounds = append(rounds, string(b))
	}
	if want := `["a",1,1,5,0] ["b",2,1,10,0] ["a",3,2,5,1] ["b",4,2,10,1] ["done",0,0,0,1]`; strings.Join(rounds, " ") != want {
		t.Errorf("progress events = %s\nwant %s", strings.Join(rounds, " "), want)
	}
	// A member's run is no walk and shows no progress.
	kids, err := h.st.ListRunsByParentRunID(context.Background(), walkID)
	if err != nil || len(kids) != 4 {
		t.Fatalf("%d members, err %v; want 4", len(kids), err)
	}
	if got := h.srv.TeamProgress(context.Background(), kids[0]); got != nil {
		t.Errorf("a member's run reads team_progress %+v", got)
	}
}

func TestTeamDefRun_LimitsTheTeamDoesNotHaveAreRefusedBeforeAnyRun(t *testing.T) {
	h := newWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "loop", limitedLoopTeam)
	req := httptest.NewRequest(http.MethodPost, "/v1/_teamdef", strings.NewReader(`{"op":"run","name":"loop","input":"go","limits":{"states":{"ghost":2}}}`))
	rec := httptest.NewRecorder()
	h.srv.handleSubstrateTeamDef(rec, req.WithContext(alicePrincipal(authz.WithMode(req.Context(), authz.ModeCompat))))
	if !strings.Contains(rec.Body.String(), `no state \"ghost\"`) {
		t.Errorf("%d %s, want the unknown state named", rec.Code, rec.Body)
	}
}
