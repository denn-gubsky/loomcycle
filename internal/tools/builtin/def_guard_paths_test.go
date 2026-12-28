package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// guardPathFamily drives one family's tool through its promote paths.
type guardPathFamily struct {
	name string
	// base is a ctx that passes the tool's own gates (its policy grants); the
	// test signs a caller in on top of it.
	base    context.Context
	exec    func(ctx context.Context, input string) (map[string]any, string, bool)
	overlay string
	// other is a different body: a create of the active content is answered
	// as a no-op (deduplicated) by some families and moves nothing.
	other string
	// versions counts the stored versions of name, in every tenant.
	versions func(name string) int
	// extra are the family's other ops that free a held name (a delete, or a
	// retire of the active version): input built from the colleague's def id.
	extra []func(colleagueDefID, name string) string
	// forkOverlay is the overlay the member dev forks with; "" is {}.
	forkOverlay string
	// noPromoteOp: the family has no promote op, so a proposal is made active
	// by a fork that names it as the parent.
	noPromoteOp bool
	// static is a name the fixture's yaml defines, staticFork an overlay a
	// member may fork it with, and active reads whether tenant has an active
	// version of a name.
	static     string
	staticFork string
	active     func(tenant, name string) bool
}

// makeActive is the input that puts the proposal defID in service.
func (f guardPathFamily) makeActive(name, defID string) string {
	if !f.noPromoteOp {
		return `{"op":"promote","def_id":"` + defID + `"}`
	}
	return `{"op":"fork","name":"` + name + `","parent_def_id":"` + defID + `","overlay":` + f.forkBody() + `}`
}

func (f guardPathFamily) forkBody() string {
	if f.forkOverlay == "" {
		return "{}"
	}
	return f.forkOverlay
}

func signIn(base context.Context, tier tools.Tier, subject string, scopes []string) context.Context {
	ident := tools.RunIdentity(base)
	ident.TenantID = "acme"
	ctx := tools.WithRunIdentity(base, ident)
	ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: "acme", Subject: subject, Scopes: scopes})
	return tools.WithCallerTier(ctx, tier)
}

// execOn runs a tool call and returns its decoded answer, its text and whether
// it was refused.
func execOn(t *testing.T) func(tools.Tool) func(ctx context.Context, input string) (map[string]any, string, bool) {
	return func(tool tools.Tool) func(ctx context.Context, input string) (map[string]any, string, bool) {
		return func(ctx context.Context, input string) (map[string]any, string, bool) {
			t.Helper()
			res, err := tool.Execute(ctx, json.RawMessage(input))
			if err != nil {
				t.Fatalf("Execute %s: %v", input, err)
			}
			if res.IsError {
				return nil, res.Text, true
			}
			return decodeResult(t, res.Text), res.Text, false
		}
	}
}

func guardPathFamilies(t *testing.T) []guardPathFamily {
	run := execOn(t)
	agent, _, agentDone := agentDefFixture(t)
	t.Cleanup(agentDone)
	skill, skillCtx, skillDone := skillDefFixture(t)
	t.Cleanup(skillDone)
	hook, _ := hookDefFixture(t)
	mcp, _, mcpDone := mcpServerDefFixture(t)
	t.Cleanup(mcpDone)
	team, _ := localTeamFixture(t)
	count := func(n int, err error) int {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	return []guardPathFamily{
		{name: "agent", versions: func(n string) int {
			r, err := agent.Store.AgentDefListByName(context.Background(), n)
			return count(len(r), err)
		}, base: localAuthorCtx("acme", []string{"any"}, []string{"*"}), exec: run(agent),
			overlay: `{"system_prompt":"p","tools":["Read"]}`, other: `{"system_prompt":"q","tools":["Read"]}`,
			extra: []func(string, string) string{
				// Retiring by name frees the name too. First, as on the
				// member's own name it leaves nothing live for the others.
				func(_, n string) string { return `{"op":"retire","name":"` + n + `"}` },
				// A create whose content is the active version's takes the
				// dedup path, which with retire_others re-sets the pointer.
				func(_, n string) string {
					return `{"op":"create","name":"` + n + `","retire_others":true,"overlay":{"system_prompt":"p","tools":["Read"]}}`
				},
				func(id, _ string) string { return `{"op":"retire","def_id":"` + id + `","retired":true}` },
			}},
		{name: "skill", versions: func(n string) int {
			r, err := skill.Store.SkillDefListByName(context.Background(), n)
			return count(len(r), err)
		}, base: skillCtx, exec: run(skill), overlay: `{"body":"b"}`, other: `{"body":"c"}`},
		{name: "hook", versions: func(n string) int {
			r, err := hook.Store.HookDefListByName(context.Background(), n)
			return count(len(r), err)
		}, base: hookTenantCtx("acme"), exec: run(hook), overlay: httpHookOverlay,
			other: strings.Replace(httpHookOverlay, "hooks.example/gate", "hooks.example/other", 1),
			extra: []func(string, string) string{func(_, name string) string { return `{"op":"delete","name":"` + name + `"}` }}},
		{name: "mcp_server", versions: func(n string) int {
			r, err := mcp.Store.MCPServerDefListByName(context.Background(), n)
			return count(len(r), err)
		}, base: tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_http"}), exec: run(mcp),
			overlay: `{"transport":"http","url":"https://n8n.example.com/mcp"}`, other: `{"transport":"http","url":"https://internal.example/mcp"}`},
		{name: "team", versions: func(n string) int {
			r, err := team.Store.TeamDefListByName(context.Background(), n)
			return count(len(r), err)
		}, base: localAuthorCtx("acme", []string{"any"}, []string{"*"}), exec: run(team),
			overlay: localTeam(`{"system_prompt":"review","tools":["Read"]}`),
			other:   localTeam(`{"system_prompt":"review again","tools":["Read"]}`),
			extra:   []func(string, string) string{func(_, name string) string { return `{"op":"delete","name":"` + name + `"}` }}},
	}
}

// TestMemberPromoteGuard_EveryPromotePathOfEveryFamilyAsksIt (RFC HP §3):
// through each family's own tool, a member is refused making its version
// active over a colleague's name by create with promote, fork with promote and
// promote — and by the ops that free a held name (an agent retire of the
// active version, a hook or team delete) — while a fork without promote stays
// open, an operator may promote that fork, and a member's own name takes every
// path.
func TestMemberPromoteGuard_EveryPromotePathOfEveryFamilyAsksIt(t *testing.T) {
	member := []string{auth.ScopeRunsCreate}
	for _, f := range append(guardPathFamilies(t), triggerGuardPathFamilies(t)...) {
		t.Run(f.name, func(t *testing.T) {
			carol := signIn(f.base, tools.TierMember, "carol", member)
			dev := signIn(f.base, tools.TierMember, "dev", member)
			ops := signIn(f.base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})
			name := "held-" + strings.ReplaceAll(f.name, "_", "-")
			mine := "mine-" + strings.ReplaceAll(f.name, "_", "-")
			create := func(name string, promote bool, overlay string) string {
				p := "true"
				if !promote {
					p = "false"
				}
				return `{"op":"create","name":"` + name + `","promote":` + p + `,"overlay":` + overlay + `}`
			}
			fork := func(name string, promote bool) string {
				p := "true"
				if !promote {
					p = "false"
				}
				return `{"op":"fork","name":"` + name + `","promote":` + p + `,"overlay":` + f.forkBody() + `}`
			}

			held, text, refused := f.exec(carol, create(name, true, f.overlay))
			if refused {
				t.Fatalf("the colleague's create: %s", text)
			}
			heldID := held["def_id"].(string)

			for what, input := range map[string]string{
				"create with promote": create(name, true, f.other),
				"fork with promote":   fork(name, true),
			} {
				before := f.versions(name)
				if _, text, refused := f.exec(dev, input); !refused || !strings.Contains(text, "held by another member") {
					t.Errorf("%s over a colleague's name: refused=%v %s", what, refused, text)
				}
				// Refused before anything is written: no version a refused
				// promote leaves behind (nor, for an MCP server, a dial).
				if after := f.versions(name); after != before {
					t.Errorf("%s over a colleague's name was refused but wrote a version (%d → %d)", what, before, after)
				}
			}
			proposal, text, refused := f.exec(dev, fork(name, false))
			if refused {
				t.Fatalf("a fork without promote was refused: %s", text)
			}
			promote := f.makeActive(name, proposal["def_id"].(string))
			if _, text, refused := f.exec(dev, promote); !refused || !strings.Contains(text, "held by another member") {
				t.Errorf("promote over a colleague's name: refused=%v %s", refused, text)
			}
			for _, input := range f.extra {
				if _, text, refused := f.exec(dev, input(heldID, name)); !refused || !strings.Contains(text, "held by another member") {
					t.Errorf("%s over a colleague's name: refused=%v %s", input(heldID, name), refused, text)
				}
			}
			if _, text, refused := f.exec(ops, promote); refused {
				t.Errorf("the operator could not promote the member's proposal: %s", text)
			}

			// The member's own name: every path, the freeing ops last.
			if _, text, refused := f.exec(dev, create(mine, true, f.overlay)); refused {
				t.Fatalf("a member's create of a free name: %s", text)
			}
			_, text, refused = f.exec(dev, fork(mine, true))
			if refused {
				t.Fatalf("a member's fork with promote of its own name: %s", text)
			}
			inactive, text, refused := f.exec(dev, fork(mine, false))
			if refused {
				t.Fatalf("a member's fork of its own name: %s", text)
			}
			if _, text, refused := f.exec(dev, f.makeActive(mine, inactive["def_id"].(string))); refused {
				t.Errorf("a member's promote over its own name: %s", text)
			}
			for _, input := range f.extra {
				if _, text, refused := f.exec(dev, input(inactive["def_id"].(string), mine)); refused {
					t.Errorf("%s over the member's own name: %s", input(inactive["def_id"].(string), mine), text)
				}
			}
		})
	}
}
