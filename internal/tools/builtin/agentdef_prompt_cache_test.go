package builtin

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
)

// RFC IL §3.5: the agent's prompt_cache block. It round-trips the overlay and
// merges per field like sampling, but is not content-identifying (Q7).

func TestAgentDef_PromptCacheRoundTripsPerField(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()

	got := storedRouting(t, tool, ctx, `{"op":"create","name":"slow","overlay":{"tier":"middle","system_prompt":"s","prompt_cache":{"ttl":"1h"}}}`)
	if want := (&config.PromptCache{TTL: "1h"}); !reflect.DeepEqual(got.PromptCache, want) {
		t.Fatalf("stored prompt_cache = %+v, want %+v", got.PromptCache, want)
	}

	// A fork naming one field keeps the parent's other, and changing only this
	// block is a new version: the dedup probe compares it although the hash
	// does not.
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"slow","overlay":{"prompt_cache":{"conversation":"off"}}}`))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	if deduped, _ := decodeResult(t, res.Text)["deduped"].(bool); deduped {
		t.Fatalf("a fork that changes only prompt_cache deduped: %s", res.Text)
	}
	defID, _ := decodeResult(t, res.Text)["def_id"].(string)
	row, err := tool.Store.AgentDefGet(ctx, defID)
	if err != nil {
		t.Fatalf("AgentDefGet(%s): %v", defID, err)
	}
	forked, ok := lookup.AgentFromDefRow(row)
	if want := (&config.PromptCache{Conversation: "off", TTL: "1h"}); !ok || !reflect.DeepEqual(forked.PromptCache, want) {
		t.Errorf("forked prompt_cache = %+v, want %+v", forked.PromptCache, want)
	}
}

func TestAgentDef_PromptCacheBadValueIsRefused(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bad","overlay":{"tier":"middle","system_prompt":"s","prompt_cache":{"ttl":"12h"}}}`))
	if !res.IsError || !strings.Contains(res.Text, "prompt_cache.ttl") {
		t.Errorf("got %s, want a refusal naming prompt_cache.ttl", res.Text)
	}
}

// RFC IL Q7: two definitions that differ only in prompt_cache hash alike.
func TestSignFromMergedDef_PromptCacheIsNotHashed(t *testing.T) {
	def := staticToMergedDef(config.AgentDef{Tier: "middle", SystemPrompt: "s", Tools: []string{"Read"}})
	before := signFromMergedDef("a", def)
	def.PromptCache = &config.PromptCache{Conversation: "off", TTL: "1h"}
	if got := signFromMergedDef("a", def); got != before {
		t.Errorf("prompt_cache changed the hash: %s, want %s", got, before)
	}
}

func TestStaticToMergedDef_CarriesPromptCache(t *testing.T) {
	in := &config.PromptCache{Conversation: "off"}
	got := staticToMergedDef(config.AgentDef{PromptCache: in}).PromptCache
	if !reflect.DeepEqual(got, in) {
		t.Errorf("staticToMergedDef prompt_cache = %+v, want %+v", got, in)
	}
	if got == in {
		t.Error("staticToMergedDef aliased the operator's block")
	}
}
