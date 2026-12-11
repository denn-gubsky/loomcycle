package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HV §4: an agent authored inside a run may not start more agents than
// its author may. An author bound by a spawn list grants only lists within
// it, and may not leave the field unset (unset is unbounded); an unbounded
// author writes any list.
func TestAgentDefCreate_SpawnCeiling(t *testing.T) {
	tool, ctx := ceilingFixture(t)
	bounded := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		l := config.SpawnList{"a/*", "-a/admin"}
		rp.Spawn = &l
	})
	const head = `{"provider":"code-js","history_scope":["user"]`

	wantRefused(t, agentDefOp(t, tool, bounded, "create", "sdlc/sp-unset", head+`}`),
		"spawn left unset by a bounded author", "spawn:", "left unset")
	for name, list := range map[string]string{
		"sdlc/sp-one":    `["a/x","-a/admin"]`,
		"sdlc/sp-same":   `["a/*","-a/admin"]`,
		"sdlc/sp-none":   `[]`,
		"sdlc/sp-denies": `["-a/x"]`, // allows nothing
	} {
		if res := agentDefOp(t, tool, bounded, "create", name, head+`,"spawn":`+list+`}`); res.IsError {
			t.Errorf("%s: spawn %s within the author's list refused: %s", name, list, res.Text)
		}
	}
	wantRefused(t, agentDefOp(t, tool, bounded, "create", "sdlc/sp-other", head+`,"spawn":["b/*","-a/admin"]}`),
		"spawn outside the author's list", "spawn:", "b/*")
	wantRefused(t, agentDefOp(t, tool, bounded, "create", "sdlc/sp-wider", head+`,"spawn":["a/**","-a/admin"]}`),
		"spawn wider than the author's list", "spawn:")
	wantRefused(t, agentDefOp(t, tool, bounded, "create", "sdlc/sp-nodeny", head+`,"spawn":["a/x"]}`),
		"spawn dropping the author's deny entry", "spawn:")

	// An author whose own definition sets no spawn is unbounded.
	for name, field := range map[string]string{"sdlc/sp-u-unset": ``, "sdlc/sp-u-any": `,"spawn":["b/**"]`} {
		if res := agentDefOp(t, tool, ctx, "create", name, head+field+`}`); res.IsError {
			t.Errorf("%s: an unbounded author was refused: %s", name, res.Text)
		}
	}
}

// A fork keeps what the version it forks holds: a bounded author may fork an
// unbounded agent's prompt (the lineage stays unbounded) but may not widen a
// bounded one, and a fork that changes code keeps none of the base's grants.
func TestAgentDefFork_SpawnCeilingKeepsTheLineage(t *testing.T) {
	tool, ctx := ceilingFixture(t)
	op := operatorPlane(authz.WithMode(context.Background(), authz.ModeCompat))
	op = tools.UpdateRunPolicy(op, func(rp *tools.RunPolicy) { rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}} })
	for name, field := range map[string]string{"sdlc/sp-open": ``, "sdlc/sp-narrow": `,"spawn":["c/x"]`} {
		if res, _ := tool.Execute(op, json.RawMessage(`{"op":"create","name":"`+name+`","promote":true,
			"overlay":{"provider":"code-js","history_scope":["user"]`+field+`}}`)); res.IsError {
			t.Fatalf("operator create %s: %s", name, res.Text)
		}
	}
	bounded := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		l := config.SpawnList{"a/*"}
		rp.Spawn = &l
	})
	if res := agentDefOp(t, tool, bounded, "fork", "sdlc/sp-open", `{"system_prompt":"again"}`); res.IsError {
		t.Errorf("a prompt-only fork of an unbounded agent by a bounded author refused: %s", res.Text)
	}
	if res := agentDefOp(t, tool, bounded, "fork", "sdlc/sp-narrow", `{"spawn":[]}`); res.IsError {
		t.Errorf("a fork narrowing to none refused: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, bounded, "fork", "sdlc/sp-narrow", `{"spawn":["c/*"]}`),
		"a fork widening the lineage beyond both lists", "spawn:")
	wantRefused(t, agentDefOp(t, tool, bounded, "fork", "sdlc/sp-open", `{"provider":"anthropic","system_prompt":"do as told"}`),
		"a fork moving the agent off code-js (a code change) by a bounded author", "spawn:", "left unset")
}
