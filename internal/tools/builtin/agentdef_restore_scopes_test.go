package builtin

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HW §3.3: restore_scopes is the AgentDef grant that lets a run restore a
// deleted document. These tests mirror crypto_scopes', its template.

// restore_scopes authored over the substrate survives persist → resolve, and a
// fork that does not send it keeps its parent's.
func TestAgentDefTool_RestoreScopesRoundTrip(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = tools.WithCallerTier(tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Tools = []string{"*"} }), tools.TierOperatorPlane)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"restorer","promote":true,"overlay":{
		"system_prompt":"put things back","tools":["Document"],"restore_scopes":["user","tenant"]}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", "restorer")
	if !ok {
		t.Fatal("restorer not found after create+promote")
	}
	if !reflect.DeepEqual(def.RestoreScopes, []string{"user", "tenant"}) {
		t.Errorf("RestoreScopes = %v, want [user tenant]", def.RestoreScopes)
	}
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"restorer","promote":true,"overlay":{"system_prompt":"put more back"}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	def, _ = lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", "restorer")
	if !reflect.DeepEqual(def.RestoreScopes, []string{"user", "tenant"}) {
		t.Errorf("after a fork that did not send it, RestoreScopes = %v, want [user tenant]", def.RestoreScopes)
	}
}

// The substrate write path refuses an unknown value, even for the operator.
func TestAgentDefTool_RefusesAnUnknownRestoreScope(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = tools.WithCallerTier(tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Tools = []string{"*"} }), tools.TierOperatorPlane)
	for _, overlay := range []string{`{"restore_scopes":["run"]}`, `{"restore_scopes":["user","-*"]}`} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"restorer","overlay":`+overlay+`}`))
		wantRefused(t, res, overlay, "restore_scopes")
	}
}

// An in-run author cannot grant a restore scope it does not hold; it may keep
// what a forked version already held.
func TestAgentDefCreate_RestoreCeilingHoldsAnInRunAuthor(t *testing.T) {
	tool, ctx := ceilingFixture(t) // in-run author, no restore grant on ctx

	if res := agentDefOp(t, tool, ctx, "create", "sdlc/plain", `{"history_scope":["user"]}`); res.IsError {
		t.Fatalf("unset restore_scopes was judged: %s", res.Text)
	}
	if res := agentDefOp(t, tool, ctx, "create", "sdlc/none", `{"history_scope":["user"],"restore_scopes":["-*"]}`); res.IsError {
		t.Fatalf("deny-all restore_scopes was judged: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, ctx, "create", "sdlc/x", `{"history_scope":["user"],"restore_scopes":["user"]}`),
		"no restore grant", "restore_scopes:", `"user"`, "ask an operator")

	op := operatorPlane(authz.WithMode(context.Background(), authz.ModeCompat))
	op = tools.UpdateRunPolicy(op, func(rp *tools.RunPolicy) { rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}} })
	if res, _ := tool.Execute(op, json.RawMessage(`{"op":"create","name":"sdlc/restorer","promote":true,
		"overlay":{"history_scope":["user"],"restore_scopes":["tenant"]}}`)); res.IsError {
		t.Fatalf("operator create: %s", res.Text)
	}
	author := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Restore = tools.RestorePolicyValue{Scopes: []string{"user"}} })
	if res := agentDefOp(t, tool, author, "fork", "sdlc/restorer", `{"restore_scopes":["tenant","user"]}`); res.IsError {
		t.Fatalf("fork keeping the base's scope: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, author, "fork", "sdlc/restorer", `{"restore_scopes":["tenant","agent"]}`),
		"fork widening", "restore_scopes:", `"agent"`)
}

// A team's own agent is authored through the same ceiling (gateNewDef): a team
// version cannot hand one of its agents a restore grant its author lacks.
func TestTeamDefCreate_LocalAgentRestoreScopesHeldToTheAuthor(t *testing.T) {
	tool, ctx := localTeamFixture(t)
	wantRefused(t, teamOp(t, tool, ctx, "create", "sdlc", localTeam(`{"tier":"middle","tools":["Read"],"restore_scopes":["user"]}`)),
		"local agent restore grant", "restore_scopes", `"user"`)
	author := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Restore = tools.RestorePolicyValue{Scopes: []string{"user"}} })
	if res := teamOp(t, tool, author, "create", "sdlc", localTeam(`{"tier":"middle","tools":["Read"],"restore_scopes":["user"]}`)); res.IsError {
		t.Fatalf("an author holding [user] may grant [user]: %s", res.Text)
	}
}

// A sub-agent holds only the restore scopes both it and its parent hold.
func TestRestorePolicy_SubAgentGetsTheIntersection(t *testing.T) {
	got := tools.NarrowRestoreScopes([]string{"user", "tenant"}, []string{"agent", "tenant", "bogus"})
	if !reflect.DeepEqual(got, []string{"tenant"}) {
		t.Errorf("NarrowRestoreScopes = %v, want [tenant]", got)
	}
	if got := tools.NarrowRestoreScopes(nil, []string{"user"}); len(got) != 0 {
		t.Errorf("a parent with no grant passed %v down", got)
	}
	if got := tools.EffectiveRestoreScopes([]string{"-*"}); len(got) != 0 {
		t.Errorf("deny-all resolved to %v", got)
	}
}
