package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// storedEvict re-reads an agent from the store and describes its evict block:
// "none", "granted" for an empty one, else its apply.
func storedEvict(t *testing.T, tool *AgentDef, name string) string {
	t.Helper()
	def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", name)
	if !ok {
		t.Fatalf("%s not found", name)
	}
	switch {
	case def.Context == nil || def.Context.Evict == nil:
		return "none"
	case def.Context.Evict.Apply == nil:
		return "granted"
	}
	return *def.Context.Evict.Apply
}

// The empty block is the whole grant: dropping it anywhere between create,
// store, reload and fork would silently take the grant away.
func TestAgentDefTool_EmptyContextEvictSurvivesCreateReloadAndFork(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)
	step := func(call, want string) string {
		t.Helper()
		res, _ := tool.Execute(ctx, json.RawMessage(call))
		if res.IsError {
			t.Fatalf("%s: %s", call, res.Text)
		}
		if got := storedEvict(t, tool, "evictor"); got != want {
			t.Errorf("after %s: evict = %s, want %s", call, got, want)
		}
		h, _ := decodeResult(t, res.Text)["content_sha256"].(string)
		return h
	}
	plain := step(`{"op":"create","name":"evictor","promote":true,"overlay":{"system_prompt":"p","tools":["Read"]}}`, "none")
	// Same content but for the block: it must mint a version, not deduplicate.
	granted := step(`{"op":"create","name":"evictor","promote":true,"overlay":{"system_prompt":"p","tools":["Read"],"context":{"evict":{}}}}`, "granted")
	if plain == granted {
		t.Error("adding evict: {} did not move the content hash")
	}
	step(`{"op":"fork","name":"evictor","promote":true,"overlay":{"system_prompt":"p2"}}`, "granted")
	step(`{"op":"fork","name":"evictor","promote":true,"overlay":{"context":{"keep_last_n":3}}}`, "granted")
	step(`{"op":"fork","name":"evictor","promote":true,"overlay":{"context":{"evict":{"apply":"now"}}}}`, "now")
	step(`{"op":"fork","name":"evictor","promote":true,"overlay":{"context":{"evict":{}}}}`, "now")
}

// A fork of a YAML agent keeps the YAML agent's grant.
func TestAgentDefTool_ForkOfAStaticAgentKeepsItsContextEvict(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	tool.Cfg.Agents["reader"] = config.AgentDef{Model: "m", SystemPrompt: "read", Tools: []string{"Read"}, Context: &config.Context{Evict: &config.ContextEvict{}}}
	res, _ := tool.Execute(operatorPlane(ctx), json.RawMessage(`{"op":"fork","name":"reader","promote":true,"overlay":{"system_prompt":"read more"}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	row, err := tool.Store.AgentDefGetActive(context.Background(), tools.RunIdentity(ctx).TenantID, "reader")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(canonJSON(t, row.Definition), `"evict":{}`) {
		t.Errorf("the fork lost the grant: %s", row.Definition)
	}
}

func TestAgentDefTool_RefusesAnUnknownContextEvictApply(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)
	for _, call := range []string{
		`{"op":"create","name":"evictor","overlay":{"system_prompt":"p","context":{"evict":{"apply":"later"}}}}`,
		`{"op":"fork","name":"researcher","overlay":{"context":{"evict":{"apply":"later"}}}}`,
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(call))
		if !res.IsError || !strings.Contains(res.Text, "context.evict.apply") {
			t.Errorf("%s = %q, want a refusal naming context.evict.apply", call, res.Text)
		}
	}
}

// The definition hash the tool computes, pinned to what it was before
// `context.evict` existed.
func TestAgentDefTool_ContextWithoutEvictKeepsItsHash(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	for overlay, want := range map[string]string{
		`{"system_prompt":"v1"}`: "sha256:f94b2e1d3f14e0d85220665c994b2fb5560c20d729ab6440596379b04c5df137",
		`{"system_prompt":"v1","context":{"mode":"recap","keep_last_n":4}}`: "sha256:dde0f7375a4ced2a040d7e352d7580464202a75505432cc730ad613d044545f7",
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"researcher","overlay":`+overlay+`}`))
		if got := decodeResult(t, res.Text)["content_sha256"]; got != want {
			t.Errorf("%s: hash = %v, want %s", overlay, got, want)
		}
	}
}
