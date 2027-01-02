package config

import (
	"reflect"
	"testing"
)

const promptCacheBase = `
defaults: { provider: anthropic, model: claude-x }
agents:
`

func loadPromptCache(t *testing.T, agents string) (*Config, error) {
	t.Helper()
	return LoadLayers(Layer{Name: "op", Data: []byte(promptCacheBase + agents)})
}

func TestPromptCache_LoadsFromYAML(t *testing.T) {
	cfg := mustLoadOn(t, promptCacheBase, `
  slow:
    prompt_cache: { ttl: 1h }
  plain-cache:
    prompt_cache: { conversation: off }
  plain: {}
`)
	if got, want := cfg.Agents["slow"].PromptCache, (&PromptCache{TTL: "1h"}); !reflect.DeepEqual(got, want) {
		t.Errorf("slow prompt_cache = %+v, want %+v", got, want)
	}
	if got := cfg.Agents["plain-cache"].PromptCache; got.ConversationOn() {
		t.Errorf("plain-cache prompt_cache = %+v, want the conversation off", got)
	}
	// RFC IL Q2: an agent without the block caches the conversation.
	if got := cfg.Agents["plain"].PromptCache; got != nil || !got.ConversationOn() {
		t.Errorf("an agent without the block has prompt_cache %+v, want nil and the conversation on", got)
	}
}

func TestPromptCache_RefusesBadValues(t *testing.T) {
	refuseTexts(t, promptCacheBase+"  a:\n    prompt_cache: ", [][2]string{
		{"{ conversation: always }", `prompt_cache.conversation must be "auto" or "off"`},
		{"{ ttl: 30m }", `prompt_cache.ttl must be "5m" or "1h"`},
		{"{ keep_alive: 30m }", `prompt_cache: unknown key "keep_alive"`},
	})
}

func TestMergePromptCache_PerField(t *testing.T) {
	base := &PromptCache{Conversation: "off", TTL: "1h"}
	want := &PromptCache{Conversation: "auto", TTL: "1h"}
	got := MergePromptCache(base, &PromptCache{Conversation: "auto"})
	if !reflect.DeepEqual(got, want) || got == base {
		t.Errorf("merged = %+v (the base itself: %v), want a new %+v", got, got == base, want)
	}
	if got := MergePromptCache(nil, &PromptCache{}); got != nil {
		t.Errorf("merging two empty blocks = %+v, want nil", got)
	}
	// The agent-level merge carries the block, per field.
	def := mergeAgentDef(AgentDef{PromptCache: &PromptCache{TTL: "1h"}}, AgentDef{PromptCache: &PromptCache{Conversation: "auto"}})
	if !reflect.DeepEqual(def.PromptCache, want) {
		t.Errorf("mergeAgentDef gave %+v, want %+v", def.PromptCache, want)
	}
}
