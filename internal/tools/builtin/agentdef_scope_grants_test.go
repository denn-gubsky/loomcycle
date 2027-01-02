package builtin

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// listGrant is one default-deny list grant on an agent definition. Every
// grant of this kind owes the same checks (TestAgentDef_ScopeGrants), so a new
// one is a row here, not a new file.
type listGrant struct {
	field string
	get   func(config.AgentDef) []string
	hold  func(*tools.RunPolicy, string) // the author's run holds this one scope
	all   []string                       // every valid scope
	a, b  string                         // two valid scopes
	bad   []string                       // overlays' values the write path refuses
	deny  bool                           // accepts the deny-all entry
}

var listGrants = []listGrant{
	{field: "crypto_scopes", all: []string{"agent", "user", "tenant", "run"}, a: "user", b: "run", bad: []string{`["global"]`, `["user","-*"]`}, deny: true,
		get:  func(d config.AgentDef) []string { return d.CryptoScopes },
		hold: func(rp *tools.RunPolicy, s string) { rp.Crypto.Scopes = []string{s} }},
	{field: "restore_scopes", all: []string{"agent", "user", "tenant"}, a: "user", b: "tenant", bad: []string{`["run"]`, `["user","-*"]`}, deny: true,
		get:  func(d config.AgentDef) []string { return d.RestoreScopes },
		hold: func(rp *tools.RunPolicy, s string) { rp.Restore.Scopes = []string{s} }},
	{field: "release_scopes", all: []string{"agent", "user", "tenant"}, a: "user", b: "tenant", bad: []string{`["run"]`, `["user","-*"]`}, deny: true,
		get:  func(d config.AgentDef) []string { return d.ReleaseScopes },
		hold: func(rp *tools.RunPolicy, s string) { rp.Release.Scopes = []string{s} }},
	{field: "document_sync", all: []string{"pull", "push"}, a: "pull", b: "push", bad: []string{`["both"]`, `["pull","pull"]`},
		get:  func(d config.AgentDef) []string { return d.DocumentSync },
		hold: func(rp *tools.RunPolicy, s string) { rp.DocumentSync = tools.DocumentSyncFor([]string{s}) }},
}

func TestAgentDef_ScopeGrants(t *testing.T) {
	for _, g := range listGrants {
		overlay := func(scopes ...string) string {
			return `{"history_scope":["user"],"` + g.field + `":["` + strings.Join(scopes, `","`) + `"]}`
		}
		holding := func(ctx context.Context, s string) context.Context {
			return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { g.hold(rp, s) })
		}
		// The stored grant comes back on reload, and a fork that does not send
		// it keeps its parent's.
		t.Run(g.field+"/round trip", func(t *testing.T) {
			tool, ctx, cleanup := agentDefFixture(t)
			defer cleanup()
			ctx = operatorPlane(ctx)
			for _, step := range []struct{ op, overlay string }{
				{"create", overlay(g.all...)}, {"fork", `{"system_prompt":"again"}`},
			} {
				res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"`+step.op+`","name":"x","promote":true,"overlay":`+step.overlay+`}`))
				if res.IsError {
					t.Fatalf("%s: %s", step.op, res.Text)
				}
				def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", "x")
				if got := g.get(def); !ok || !reflect.DeepEqual(got, g.all) {
					t.Errorf("after %s: %s = %v (found %v), want %v", step.op, g.field, got, ok, g.all)
				}
			}
		})
		// The write path refuses an invalid value even from the operator.
		t.Run(g.field+"/invalid value", func(t *testing.T) {
			tool, ctx, cleanup := agentDefFixture(t)
			defer cleanup()
			for _, v := range g.bad {
				wantRefused(t, agentDefOp(t, tool, operatorPlane(ctx), "create", "x", `{"`+g.field+`":`+v+`}`), v, g.field)
			}
		})
		// An in-run author grants only what it holds, plus what the forked
		// version already had; naming no scope is never judged.
		t.Run(g.field+"/author ceiling", func(t *testing.T) {
			tool, ctx := ceilingFixture(t)
			if res := agentDefOp(t, tool, ctx, "create", "sdlc/plain", `{"history_scope":["user"]}`); res.IsError {
				t.Fatalf("unset was judged: %s", res.Text)
			}
			if g.deny {
				if res := agentDefOp(t, tool, ctx, "create", "sdlc/none", overlay("-*")); res.IsError {
					t.Fatalf("deny-all was judged: %s", res.Text)
				}
			}
			wantRefused(t, agentDefOp(t, tool, ctx, "create", "sdlc/x", overlay(g.a)), "no grant held", g.field+":", `"`+g.a+`"`, "ask an operator")
			wantRefused(t, agentDefOp(t, tool, holding(ctx, g.a), "create", "sdlc/x", overlay(g.a, g.b)), "create wider", g.field+":", `"`+g.b+`"`)

			op := tools.UpdateRunPolicy(operatorPlane(authz.WithMode(context.Background(), authz.ModeCompat)),
				func(rp *tools.RunPolicy) { rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}} })
			if res, _ := tool.Execute(op, json.RawMessage(`{"op":"create","name":"sdlc/base","promote":true,"overlay":`+overlay(g.b)+`}`)); res.IsError {
				t.Fatalf("operator create: %s", res.Text)
			}
			if res := agentDefOp(t, tool, holding(ctx, g.a), "fork", "sdlc/base", overlay(g.b, g.a)); res.IsError {
				t.Fatalf("fork keeping the base's scope: %s", res.Text)
			}
			wantRefused(t, agentDefOp(t, tool, ctx, "fork", "sdlc/base", overlay(g.b, g.a)), "fork wider", g.field+":", `"`+g.a+`"`)
		})
		// A team's own agent is held to the same ceiling.
		t.Run(g.field+"/team-local agent", func(t *testing.T) {
			tool, ctx := localTeamFixture(t)
			team := localTeam(`{"tier":"middle","tools":["Read"],"` + g.field + `":["` + g.a + `"]}`)
			wantRefused(t, teamOp(t, tool, ctx, "create", "sdlc", team), "no grant held", g.field, `"`+g.a+`"`)
			if res := teamOp(t, tool, holding(ctx, g.a), "create", "sdlc", team); res.IsError {
				t.Fatalf("an author holding it may grant it: %s", res.Text)
			}
		})
	}
}

// A sub-agent holds only the scopes both it and its parent hold.
func TestNarrowScopes_SubAgentGetsTheIntersection(t *testing.T) {
	for name, f := range map[string]struct {
		narrow    func(parent, child []string) []string
		effective func([]string) []string
	}{
		"crypto":  {tools.NarrowCryptoScopes, tools.EffectiveCryptoScopes},
		"restore": {tools.NarrowRestoreScopes, tools.EffectiveRestoreScopes},
		"release": {tools.NarrowReleaseScopes, tools.EffectiveReleaseScopes},
	} {
		if got := f.narrow([]string{"user", "tenant"}, []string{"agent", "tenant", "bogus"}); !reflect.DeepEqual(got, []string{"tenant"}) {
			t.Errorf("%s: narrowed to %v, want [tenant]", name, got)
		}
		if got := f.narrow(nil, []string{"user"}); len(got) != 0 {
			t.Errorf("%s: a parent with no grant passed %v down", name, got)
		}
		if got := f.effective([]string{"-*"}); len(got) != 0 {
			t.Errorf("%s: deny-all resolved to %v", name, got)
		}
	}
}
