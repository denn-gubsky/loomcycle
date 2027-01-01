package http

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A walk started with a function_key books every model call in it under that
// key, a member's sub-agent's too, whether the caller waits or detaches; what
// the caller wrote into the runtime's own fields is dropped.
func TestTeamDefRun_AFunctionKeyIsOnEveryRunAndOnTheWholeSpend(t *testing.T) {
	for _, mode := range []string{"", `,"mode":"detach"`} {
		h := newStampHarness(t)
		seedTenantTeam(t, h.st, "acme", "deep", `{"entry":"d","states":[`+
			`{"state":"d","handler":{"kind":"agent","agent":"delegator"}},{"state":"done","handler":{"kind":"terminal"}}],`+
			`"transitions":[{"from":"d","to":"done","on":"success"}]}`)
		walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"deep","input":"go"`+mode+
			`,"parent_context":{"function_key":"app:a","root_agent_run_id":"root-1","tier_at_run":"pro","board_chunk_id":"forged"}}`)
		waitRunEnded(t, h.st, walkID)

		ctx := context.Background()
		runs, _, err := h.st.ListRunsByWalk(ctx, "acme", walkID, 100, "")
		if err != nil || len(runs) != 3 {
			t.Fatalf("mode %q: the walk has %d runs (%v), want its own, the member and the member's sub-agent", mode, len(runs), err)
		}
		for _, r := range runs {
			pc := r.ParentContext
			if pc == nil || pc.FunctionKey != "app:a" || pc.RootAgentRunID != "root-1" || pc.TierAtRun != "pro" || pc.BoardChunkID != "" {
				t.Errorf("mode %q: run %s (%s) carries %+v, want the caller's three fields alone", mode, r.ID, r.AgentID, pc)
			}
		}
		rows, err := h.st.UsageReport(ctx, store.UsageQuery{TenantID: "acme", GroupBy: []store.UsageDimension{store.UsageByFunctionKey}})
		if err != nil || len(rows) != 1 || rows[0].FunctionKey != "app:a" {
			t.Errorf("mode %q: usage by key = %+v, %v; want everything under app:a", mode, rows, err)
		}
	}
}

// A walk started inside a run keeps that run's key: its own row shows it, and a
// start that would move the spend elsewhere is refused before a run exists.
func TestTeamDefRun_ANestedWalkKeepsItsStartersFunctionKey(t *testing.T) {
	h := newStampHarness(t)
	seedTenantTeam(t, h.st, "acme", "one", `{"entry":"a","states":[`+
		`{"state":"a","handler":{"kind":"agent","agent":"writer"}},{"state":"done","handler":{"kind":"terminal"}}],`+
		`"transitions":[{"from":"a","to":"done","on":"success"}]}`)
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{
		TenantID: "acme", UserID: "alice", AgentID: "member", ParentContext: &store.ParentContext{FunctionKey: "app:a"}})

	res, err := h.srv.TeamDef(ctx, json.RawMessage(`{"op":"run","name":"one","input":"x","parent_context":{"function_key":"app:b"}}`))
	if err != nil || !res.IsError || !strings.Contains(res.Text, "function_key") {
		t.Fatalf("changing the key = %v %s, want it refused by name", err, res.Text)
	}
	if rows, _, _ := h.st.ListWalks(ctx, store.WalkFilter{}, 10, ""); len(rows) != 0 {
		t.Errorf("a refused start left %d walks", len(rows))
	}
	if res, err = h.srv.TeamDef(ctx, json.RawMessage(`{"op":"run","name":"one","input":"x"}`)); err != nil || res.IsError {
		t.Fatalf("run = %v %s", err, res.Text)
	}
	rows, _, err := h.st.ListWalks(ctx, store.WalkFilter{}, 10, "")
	if err != nil || len(rows) != 1 || rows[0].ParentContext == nil || rows[0].ParentContext.FunctionKey != "app:a" {
		t.Errorf("walks = %+v, %v; want one showing its starter's key", rows, err)
	}
}

// A poll-mode walk, the background child of a run, is booked the same way: it
// may fill a field its starter left empty, and every run in it has both.
func TestTeamDefRun_APollModeWalkCarriesTheFunctionKey(t *testing.T) {
	h := newStampHarness(t)
	seedTenantTeam(t, h.st, "acme", "deep", `{"entry":"d","states":[`+
		`{"state":"d","handler":{"kind":"agent","agent":"delegator"}},{"state":"done","handler":{"kind":"terminal"}}],`+
		`"transitions":[{"from":"d","to":"done","on":"success"}]}`)
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{
		TenantID: "acme", UserID: "alice", AgentID: "member", ParentContext: &store.ParentContext{TierAtRun: "pro"}})
	ctx = tools.WithIterationBudget(tools.WithBackground(ctx, tools.NewBackground(context.Background())), 2, 10, false)

	res, err := h.srv.TeamDef(ctx, json.RawMessage(`{"op":"run","name":"deep","input":"go","mode":"poll","parent_context":{"function_key":"app:a"}}`))
	if err != nil || res.IsError {
		t.Fatalf("run = %v %s", err, res.Text)
	}
	var started struct {
		RunID string `json:"run_id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(res.Text), &started); err != nil || started.State != "running" {
		t.Fatalf("answer %s (%v), want a running walk", res.Text, err)
	}
	waitRunEnded(t, h.st, started.RunID)
	runs, _, err := h.st.ListRunsByWalk(ctx, "acme", started.RunID, 100, "")
	if err != nil || len(runs) != 3 {
		t.Fatalf("the walk has %d runs (%v), want 3", len(runs), err)
	}
	for _, r := range runs {
		if pc := r.ParentContext; pc == nil || pc.FunctionKey != "app:a" || pc.TierAtRun != "pro" {
			t.Errorf("run %s (%s) carries %+v, want the key and its starter's tier", r.ID, r.AgentID, pc)
		}
	}
}
