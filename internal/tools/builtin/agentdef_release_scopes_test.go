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

// RFC IB Q7: release_scopes is the AgentDef grant that lets a run take and
// delete document releases. These tests mirror restore_scopes', its template.

// release_scopes authored over the substrate survives persist → resolve, and a
// fork that does not send it keeps its parent's.
func TestAgentDefTool_ReleaseScopesRoundTrip(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = tools.WithCallerTier(tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Tools = []string{"*"} }), tools.TierOperatorPlane)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"releaser","promote":true,"overlay":{
		"system_prompt":"mark the set","tools":["Document"],"release_scopes":["user","tenant"]}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", "releaser")
	if !ok {
		t.Fatal("releaser not found after create+promote")
	}
	if !reflect.DeepEqual(def.ReleaseScopes, []string{"user", "tenant"}) {
		t.Errorf("ReleaseScopes = %v, want [user tenant]", def.ReleaseScopes)
	}
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"releaser","promote":true,"overlay":{"system_prompt":"mark it again"}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	def, _ = lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", "releaser")
	if !reflect.DeepEqual(def.ReleaseScopes, []string{"user", "tenant"}) {
		t.Errorf("after a fork that did not send it, ReleaseScopes = %v, want [user tenant]", def.ReleaseScopes)
	}
}

// The substrate write path refuses an unknown value, even for the operator.
func TestAgentDefTool_RefusesAnUnknownReleaseScope(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = tools.WithCallerTier(tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Tools = []string{"*"} }), tools.TierOperatorPlane)
	for _, overlay := range []string{`{"release_scopes":["run"]}`, `{"release_scopes":["user","-*"]}`} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"releaser","overlay":`+overlay+`}`))
		wantRefused(t, res, overlay, "release_scopes")
	}
}

// An in-run author cannot grant a release scope it does not hold; it may keep
// what a forked version already held.
func TestAgentDefCreate_ReleaseCeilingHoldsAnInRunAuthor(t *testing.T) {
	tool, ctx := ceilingFixture(t) // in-run author, no release grant on ctx

	if res := agentDefOp(t, tool, ctx, "create", "sdlc/plain", `{"history_scope":["user"]}`); res.IsError {
		t.Fatalf("unset release_scopes was judged: %s", res.Text)
	}
	if res := agentDefOp(t, tool, ctx, "create", "sdlc/none", `{"history_scope":["user"],"release_scopes":["-*"]}`); res.IsError {
		t.Fatalf("deny-all release_scopes was judged: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, ctx, "create", "sdlc/x", `{"history_scope":["user"],"release_scopes":["user"]}`),
		"no release grant", "release_scopes:", `"user"`, "ask an operator")

	op := operatorPlane(authz.WithMode(context.Background(), authz.ModeCompat))
	op = tools.UpdateRunPolicy(op, func(rp *tools.RunPolicy) { rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}} })
	if res, _ := tool.Execute(op, json.RawMessage(`{"op":"create","name":"sdlc/releaser","promote":true,
		"overlay":{"history_scope":["user"],"release_scopes":["tenant"]}}`)); res.IsError {
		t.Fatalf("operator create: %s", res.Text)
	}
	author := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Release = tools.ReleasePolicyValue{Scopes: []string{"user"}} })
	if res := agentDefOp(t, tool, author, "fork", "sdlc/releaser", `{"release_scopes":["tenant","user"]}`); res.IsError {
		t.Fatalf("fork keeping the base's scope: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, author, "fork", "sdlc/releaser", `{"release_scopes":["tenant","agent"]}`),
		"fork widening", "release_scopes:", `"agent"`)
}

// A team's own agent is authored through the same ceiling (gateNewDef): a team
// version cannot hand one of its agents a release grant its author lacks.
func TestTeamDefCreate_LocalAgentReleaseScopesHeldToTheAuthor(t *testing.T) {
	tool, ctx := localTeamFixture(t)
	wantRefused(t, teamOp(t, tool, ctx, "create", "sdlc", localTeam(`{"tier":"middle","tools":["Read"],"release_scopes":["user"]}`)),
		"local agent release grant", "release_scopes", `"user"`)
	author := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Release = tools.ReleasePolicyValue{Scopes: []string{"user"}} })
	if res := teamOp(t, tool, author, "create", "sdlc", localTeam(`{"tier":"middle","tools":["Read"],"release_scopes":["user"]}`)); res.IsError {
		t.Fatalf("an author holding [user] may grant [user]: %s", res.Text)
	}
}

// A sub-agent holds only the release scopes both it and its parent hold.
func TestReleasePolicy_SubAgentGetsTheIntersection(t *testing.T) {
	got := tools.NarrowReleaseScopes([]string{"user", "tenant"}, []string{"agent", "tenant", "bogus"})
	if !reflect.DeepEqual(got, []string{"tenant"}) {
		t.Errorf("NarrowReleaseScopes = %v, want [tenant]", got)
	}
	if got := tools.NarrowReleaseScopes(nil, []string{"user"}); len(got) != 0 {
		t.Errorf("a parent with no grant passed %v down", got)
	}
	if got := tools.EffectiveReleaseScopes([]string{"-*"}); len(got) != 0 {
		t.Errorf("deny-all resolved to %v", got)
	}
}
