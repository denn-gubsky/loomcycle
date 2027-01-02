package builtin

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// a2aServerCardDefFixture builds an A2AServerCardDef tool over in-memory
// SQLite + a stub Config with one yaml template. Returns a ctx with a
// permissive policy (scopes=[any]); per-test code overrides for
// scope-specific cases.
func a2aServerCardDefFixture(t *testing.T) (*A2AServerCardDef, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	cfg := &config.Config{
		A2AServerCards: map[string]config.A2AServerCard{
			"jobs-card": {
				Name:         "jobs-card",
				Description:  "exposes the jobs agents",
				Provider:     config.A2AServerCardProvider{Organization: "Acme"},
				Capabilities: config.A2AServerCardCaps{Streaming: true},
				ExposedAgents: []config.A2AExposedAgent{
					{AgentName: "job-search", SkillID: "search"},
				},
				SecuritySchemes: []config.A2ASecurityScheme{{Kind: "http", Scheme: "bearer"}},
			},
		},
	}
	tool := &A2AServerCardDef{
		Store:               s,
		Cfg:                 cfg,
		MaxDefinitionBytes:  131072,
		MaxDescriptionBytes: 8192,
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "a2a-orchestrator")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test"})
	// Off a run, as the operator: whom the promote guard lets through is
	// def_guard_trigger_families_test.go's subject.
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	ctx = tools.WithA2AServerCardDefPolicy(ctx, tools.A2AServerCardDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: "a2a-orchestrator",
	})
	return tool, ctx, func() { _ = s.Close() }
}

func TestA2AServerCardDefTool_CreateRefusesACardThatCannotBeServed(t *testing.T) {
	tool, ctx, cleanup := a2aServerCardDefFixture(t)
	defer cleanup()
	wantCreatesRefused(t, tool, ctx, []badOverlay{
		{"no exposed agent", `{"description":"d"}`, "exposed_agents"},
		{"exposed agent without a name", `{"exposed_agents":[{"skill_id":"x"}]}`, "agent_name required"},
		{"unknown security scheme", `{"exposed_agents":[{"agent_name":"a"}],"security_schemes":[{"kind":"basic"}]}`, "unknown kind"},
		{"signing key is not a variable name", `{"exposed_agents":[{"agent_name":"a"}],"sign_with_key_env":"not a var"}`, "sign_with_key_env"},
	})
}
