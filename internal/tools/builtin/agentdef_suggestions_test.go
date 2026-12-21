package builtin

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
)

// RFC IS §4.1: the agent's suggestions block. It round-trips the overlay and
// merges per field like sampling, but is not content-identifying.

func TestAgentDef_SuggestionsRoundTripsPerField(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()

	on := true
	got := storedRouting(t, tool, ctx, `{"op":"create","name":"chatty","overlay":{"tier":"middle","system_prompt":"s","suggestions":{"enabled":true}}}`)
	if want := (&config.Suggestions{Enabled: &on}); !reflect.DeepEqual(got.Suggestions, want) {
		t.Fatalf("stored suggestions = %+v, want %+v", got.Suggestions, want)
	}

	// A fork naming one field keeps the other, and changing only this block
	// is a new version though the hash does not move.
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"chatty","overlay":{"suggestions":{"max_words":6}}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	if deduped, _ := decodeResult(t, res.Text)["deduped"].(bool); deduped {
		t.Fatalf("a fork that changes only suggestions deduped: %s", res.Text)
	}
	defID, _ := decodeResult(t, res.Text)["def_id"].(string)
	row, err := tool.Store.AgentDefGet(ctx, defID)
	if err != nil {
		t.Fatalf("AgentDefGet(%s): %v", defID, err)
	}
	forked, ok := lookup.AgentFromDefRow(row)
	if want := (&config.Suggestions{Enabled: &on, MaxWords: 6}); !ok || !reflect.DeepEqual(forked.Suggestions, want) {
		t.Errorf("forked suggestions = %+v, want %+v", forked.Suggestions, want)
	}
}

func TestAgentDef_SuggestionsBadValueIsRefused(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bad","overlay":{"tier":"middle","system_prompt":"s","suggestions":{"max_words":40}}}`))
	if !res.IsError || !strings.Contains(res.Text, "suggestions.max_words") {
		t.Errorf("got %s, want a refusal naming suggestions.max_words", res.Text)
	}
}

func TestSignFromMergedDef_SuggestionsAreNotHashed(t *testing.T) {
	def := staticToMergedDef(config.AgentDef{Tier: "middle", SystemPrompt: "s", Tools: []string{"Read"}})
	before := signFromMergedDef("a", def)
	on := true
	def.Suggestions = &config.Suggestions{Enabled: &on, MaxWords: 5}
	if got := signFromMergedDef("a", def); got != before {
		t.Errorf("suggestions changed the hash: %s, want %s", got, before)
	}
}

func TestStaticToMergedDef_CarriesSuggestions(t *testing.T) {
	on := true
	in := &config.Suggestions{Enabled: &on}
	got := staticToMergedDef(config.AgentDef{Suggestions: in}).Suggestions
	if !reflect.DeepEqual(got, in) {
		t.Errorf("staticToMergedDef suggestions = %+v, want %+v", got, in)
	}
	if got == in {
		t.Error("staticToMergedDef aliased the operator's block")
	}
}
