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

// A fork by a bounded author always gets a spawn list within the AUTHOR's,
// whatever the base holds and even when only the prompt changes (owner ruling
// 2026-12-11, replacing RFC HV §4's "a prompt-only fork keeps the lineage's
// spawn"). A base list wider than the author's, or unset, is not narrowed
// silently: the fork is refused unless its overlay supplies a list the
// author's covers. An unbounded author keeps the lineage's list.
func TestAgentDefFork_SpawnCeilingHoldsAForkToTheAuthorsList(t *testing.T) {
	tool, ctx := ceilingFixture(t)
	op := operatorPlane(authz.WithMode(context.Background(), authz.ModeCompat))
	op = tools.UpdateRunPolicy(op, func(rp *tools.RunPolicy) { rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}} })
	for name, field := range map[string]string{"sdlc/sp-open": ``, "sdlc/sp-narrow": `,"spawn":["c/x"]`, "sdlc/sp-inside": `,"spawn":["a/x"]`} {
		if res, _ := tool.Execute(op, json.RawMessage(`{"op":"create","name":"`+name+`","promote":true,
			"overlay":{"provider":"code-js","history_scope":["user"]`+field+`}}`)); res.IsError {
			t.Fatalf("operator create %s: %s", name, res.Text)
		}
	}
	bounded := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		l := config.SpawnList{"a/*"}
		rp.Spawn = &l
	})
	wantRefused(t, agentDefOp(t, tool, bounded, "fork", "sdlc/sp-open", `{"system_prompt":"again"}`),
		"a prompt-only fork of an unbounded agent by a bounded author", "spawn:", "send spawn")
	wantRefused(t, agentDefOp(t, tool, bounded, "fork", "sdlc/sp-narrow", `{"system_prompt":"again"}`),
		"a prompt-only fork of an agent whose list is outside the author's", "spawn:", "c/x")
	wantRefused(t, agentDefOp(t, tool, bounded, "fork", "sdlc/sp-narrow", `{"spawn":["c/*"]}`),
		"a fork widening the lineage", "spawn:")
	for name, overlay := range map[string]string{
		"sdlc/sp-open":   `{"system_prompt":"again","spawn":["a/x"]}`, // supplies a list within the author's
		"sdlc/sp-narrow": `{"spawn":[]}`,                              // narrows to none
		"sdlc/sp-inside": `{"system_prompt":"again"}`,                 // the base's list is already within
	} {
		if res := agentDefOp(t, tool, bounded, "fork", name, overlay); res.IsError {
			t.Errorf("fork %s with %s refused: %s", name, overlay, res.Text)
		}
	}
	// An unbounded author keeps whatever the lineage holds.
	if res := agentDefOp(t, tool, ctx, "fork", "sdlc/sp-narrow", `{"system_prompt":"once more","spawn":["c/x"]}`); res.IsError {
		t.Errorf("an unbounded author's fork refused: %s", res.Text)
	}
}
