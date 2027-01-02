package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
)

// A definition routes by a provider/model pin OR by a tier, never both. These
// tests pin how AgentDef create/fork keep it one choice: the live incident was
// a fork that added provider:ollama-local + a model to a tier:middle agent,
// kept the tier, and fell back to a paid provider the author meant to leave.

// storedRouting forks/creates through the tool and returns the stored row's
// routing fields as the runtime reads them back (lookup.AgentFromDefRow).
func storedRouting(t *testing.T, tool *AgentDef, ctx context.Context, call string) config.AgentDef {
	t.Helper()
	res, _ := tool.Execute(ctx, json.RawMessage(call))
	if res.IsError {
		t.Fatalf("%s: %s", call, res.Text)
	}
	defID, _ := decodeResult(t, res.Text)["def_id"].(string)
	row, err := tool.Store.AgentDefGet(ctx, defID)
	if err != nil {
		t.Fatalf("AgentDefGet(%s): %v", defID, err)
	}
	def, ok := lookup.AgentFromDefRow(row)
	if !ok {
		t.Fatalf("AgentFromDefRow(%s) failed: %s", defID, row.Definition)
	}
	return def
}

// A fork that sends one choice drops the other, which would still win when
// the stored version is resolved. Queue-aware routing chooses among a tier's
// candidates, so it goes with the tier. Effort qualifies either and stays.
func TestAgentDefFork_AChoiceOfRouteReplacesTheParents(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	tool.Cfg.Agents["planner"] = config.AgentDef{Tier: "middle", Effort: "high"}
	storedRouting(t, tool, ctx, createInput("walker", `{"tier":"middle","effort":"high","routing":{"queue_aware":true}}`))

	for _, tc := range []struct {
		what, parent, overlay         string
		provider, model, tier, effort string
	}{
		{"a tier to a pin", "walker", `{"provider":"ollama-local","model":"qwen3:32b"}`, "ollama-local", "qwen3:32b", "", "high"},
		// A model alone is a pin too.
		{"a tier to a model", "walker", `{"model":"local-medium"}`, "", "local-medium", "", "high"},
		{"a yaml agent's tier to a pin", "planner", `{"provider":"ollama-local","model":"qwen3:32b"}`, "ollama-local", "qwen3:32b", "", "high"},
		// "researcher" is a yaml agent pinned to anthropic/claude-haiku-4-5.
		{"a yaml agent's pin to a tier", "researcher", `{"tier":"low"}`, "", "", "low", ""},
	} {
		t.Run(tc.what, func(t *testing.T) {
			got := storedRouting(t, tool, ctx, `{"op":"fork","name":"`+tc.parent+`","overlay":`+tc.overlay+`}`)
			if got.Provider != tc.provider || got.Model != tc.model || got.Tier != tc.tier || got.Effort != tc.effort || got.Routing != nil {
				t.Errorf("stored provider %q model %q tier %q effort %q routing %+v, want %q %q %q %q and no routing",
					got.Provider, got.Model, got.Tier, got.Effort, got.Routing, tc.provider, tc.model, tc.tier, tc.effort)
			}
		})
	}
}

func TestAgentDef_BothRoutesAtOnceAreRefused(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	const (
		pinAndTier = "cannot set both explicit provider/model pin and tier (pick one)" // the yaml loader's wording
		queueOnPin = "routing.queue_aware chooses among a tier's candidates"
	)
	for _, tc := range []struct{ op, name, overlay, mentions string }{
		{"create", "both", `{"provider":"anthropic","model":"claude-haiku-4-5","tier":"middle"}`, pinAndTier},
		{"fork", "researcher", `{"provider":"ollama-local","tier":"middle"}`, pinAndTier},
		{"fork", "researcher", `{"model":"qwen3:32b","tier":"middle"}`, pinAndTier},
		{"create", "both", `{"provider":"anthropic","model":"claude-haiku-4-5","routing":{"queue_aware":true}}`, queueOnPin},
		// The overlay alone is fine; its parent is pinned.
		{"fork", "researcher", `{"routing":{"queue_aware":true}}`, queueOnPin},
	} {
		wantRefused(t, agentDefOp(t, tool, ctx, tc.op, tc.name, tc.overlay), tc.op+" "+tc.overlay, tc.mentions)
	}
	if _, err := tool.Store.AgentDefGetActive(ctx, "", "both"); err == nil {
		t.Error("a refused create still stored a row")
	}
}
