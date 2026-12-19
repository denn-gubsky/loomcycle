package builtin

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IO §5: a member is ceilinged by a workspace grant of nothing, so it
// cannot give an agent's programs an app grant, on create or by
// registration.
func TestCeilWorkspace_MemberCannotAuthorAnApp(t *testing.T) {
	tool, _, cleanup := agentDefFixture(t)
	defer cleanup()
	member := tools.WithCallerTier(memberPrincipalCtx(t, "acme"), tools.TierMember)
	member = tools.WithRunIdentity(member, tools.RunIdentityValue{TenantID: "acme", UserID: "bob"})
	member = tools.UpdateRunPolicy(member, func(rp *tools.RunPolicy) {
		rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}}
		rp.Skill = tools.SkillPolicyValue{Granted: true}
		rp.Tools = []string{"*"}
		rp.ACL = narrowMemberACL(t) // invoke narrowed to Read and Context
	})
	const rest = `"provider":"anthropic","system_prompt":"x","tools":["Read"],"memory_scopes":["-*"],"sql_scopes":["-*"],"history_scope":["-*"],"skills":["-*"]`
	if res := agentDefOp(t, tool, member, "create", "plain", `{`+rest+`}`); res.IsError {
		t.Fatalf("fixture: the member cannot create a plain agent: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, member, "create", "app", `{`+rest+`,"workspace":{"app":{"tools":{"Read":["call"]}}}}`),
		"an app grant by a member", "workspace.app")
}

// RFC IO §5: an in-run author gives an app grant only within its own run's:
// the tools, names and scopes its grant names, a rate and budget no larger.
// The operator plane stores it, and a fork that does not send it keeps it.
func TestAgentDefCreate_AppCeilingAndRoundTrip(t *testing.T) {
	tool, ctx := ceilingFixture(t)
	held := &config.AgentWorkspaceApp{Tools: map[string][]string{"Read": {"call"}, "Calc": {"call"}}, Scopes: []string{"agent"}, RatePerS: 10,
		ModelBudget: &config.AppModelBudget{Tokens: 1000, USD: 1}}
	// The author holds the user scope in memory and SQL, but not in its app
	// grant: the definition may list it, its app grant may not.
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"agent", "user"}}
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"agent", "user"}}
	})
	author := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Workspace = tools.WorkspacePolicyValue{Read: true, Open: true, App: held}
	})
	const head = `{"tools":["Read"],"history_scope":["user"],"memory_scopes":["agent","user"],"sql_scopes":["agent","user"],"workspace":{"ops":["read"],"app":`
	if res := agentDefOp(t, tool, author, "create", "sdlc/a1", head+`{"tools":{"Read":["call"]},"scopes":["agent"],"rate_per_s":5}}}`); res.IsError {
		t.Fatalf("an app grant within the author's own refused: %s", res.Text)
	}
	sharer := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		h := held.Clone()
		h.Shared = true
		rp.Workspace = tools.WorkspacePolicyValue{Read: true, Open: true, App: h}
	})
	if res := agentDefOp(t, tool, sharer, "create", "sdlc/a4", head+`{"tools":{"Read":["call"]},"rate_per_s":5,"shared":true}}}`); res.IsError {
		t.Fatalf("workspace.app.shared by an author holding it refused: %s", res.Text)
	}
	// A fork's ceiling is widened by the version it forks (unionApp), as
	// for every other key: an author lacking workspace.app.shared may fork a version
	// that holds it, and keeps it, but cannot add it to one that does not.
	for _, tc := range []struct{ why, overlay string }{
		{"a fork that does not send the workspace", `{"system_prompt":"forked"}`},
		{"a fork that sends workspace.app.shared again", head + `{"tools":{"Read":["call"]},"rate_per_s":5,"shared":true}}}`},
	} {
		res := agentDefOp(t, tool, author, "fork", "sdlc/a4", tc.overlay)
		if res.IsError {
			t.Fatalf("%s, by an author lacking workspace.app.shared: %s", tc.why, res.Text)
		}
		var out struct {
			Definition struct {
				Workspace *config.AgentWorkspace `json:"workspace"`
			} `json:"definition"`
		}
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil || out.Definition.Workspace == nil || out.Definition.Workspace.App == nil || !out.Definition.Workspace.App.Shared {
			t.Errorf("%s: the fork dropped the base's workspace.app.shared: %s", tc.why, res.Text)
		}
	}
	wantRefused(t, agentDefOp(t, tool, author, "fork", "sdlc/a1", head+`{"tools":{"Read":["call"]},"scopes":["agent"],"rate_per_s":5,"shared":true}}}`),
		"workspace.app.shared added by a fork of a version without it", "workspace.app.shared")
	for _, tc := range []struct{ app, why, mentions string }{
		{`{"tools":{"Calc":["call","call:to"]},"rate_per_s":5}`, "a name the author lacks", `"call:to"`},
		{`{"tools":{"Read":["call"]},"scopes":["user"],"rate_per_s":5}`, "a scope the author lacks", `"user"`},
		{`{"tools":{"Read":["call"]},"rate_per_s":20}`, "a higher rate", "rate_per_s"},
		{`{"tools":{"Read":["call"]}}`, "the default rate, above the author's", "rate_per_s"},
		{`{"tools":{"Read":["call"]},"rate_per_s":5,"model_budget":{"tokens":2000}}`, "a larger budget", "model_budget"},
		{`{"tools":{"Read":["call"]},"rate_per_s":5,"model_budget":{"tokens":10}}`, "no dollar cap under the author's", "model_budget.usd"},
		{`{"tools":{"Read":["call"]},"rate_per_s":5,"shared":true}`, "workspace.app.shared the author lacks", "workspace.app.shared"},
	} {
		wantRefused(t, agentDefOp(t, tool, author, "create", "sdlc/a2", head+tc.app+`}}`), tc.why, "workspace.app", tc.mentions)
	}
	noApp := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Workspace = tools.WorkspacePolicyValue{Read: true, Open: true} })
	wantRefused(t, agentDefOp(t, tool, noApp, "create", "sdlc/a3", head+`{"tools":{"Read":["call"]}}}}`),
		"an app grant by an author with none", "workspace.app")

	tool2, opCtx, cleanup := agentDefFixture(t)
	defer cleanup()
	opCtx = operatorPlane(opCtx)
	want := &config.AgentWorkspace{Ops: []string{"read"}, Open: true,
		App: &config.AgentWorkspaceApp{Tools: map[string][]string{"Read": {"call"}}, Scopes: []string{"user"}, RatePerS: 5, Shared: true}}
	for _, step := range []struct{ op, prompt, field string }{
		{"create", "app", `,"workspace":{"ops":["read"],"open":true,"app":{"tools":{"Read":["call"]},"scopes":["user"],"rate_per_s":5,"shared":true}}`},
		{"fork", "app more", ``},
	} {
		res, _ := tool2.Execute(opCtx, json.RawMessage(`{"op":"`+step.op+`","name":"ws-app","promote":true,"overlay":{
			"system_prompt":"`+step.prompt+`","tools":["Read"]`+step.field+`}}`))
		if res.IsError {
			t.Fatalf("%s: %s", step.op, res.Text)
		}
		if got := lookupWorkspace(t, tool2, "ws-app"); !reflect.DeepEqual(got, want) {
			t.Errorf("after %s: workspace = %+v, want %+v", step.op, got, want)
		}
	}
	// The merged definition is held to its own tools and scopes, the
	// operator's included.
	for _, tc := range []struct{ field, code string }{
		{`"tools":["Read"],"workspace":{"open":true,"app":{"tools":{"Path":["ls"]}}}`, "app_tool_not_granted"},
		{`"tools":["Read"],"workspace":{"open":true,"app":{"tools":{"Read":["call"]},"scopes":["tenant"]}}`, "app_scope_not_granted"},
		{`"tools":["Read"],"workspace":{"open":true,"app":{"tools":{"Git":["status"]}}}`, "app_op_forbidden"},
	} {
		res, _ := tool2.Execute(opCtx, json.RawMessage(`{"op":"create","name":"ws-appbad","overlay":{"system_prompt":"x",`+tc.field+`}}`))
		if !res.IsError || !strings.Contains(res.Text, tc.code) {
			t.Errorf("%s: %s, want %s", tc.field, res.Text, tc.code)
		}
	}
}
