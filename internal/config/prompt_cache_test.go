package config

import (
	"reflect"
	"strings"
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
	cfg, err := loadPromptCache(t, `
  slow:
    prompt_cache: { ttl: 1h }
  plain-cache:
    prompt_cache: { conversation: off }
  plain: {}
`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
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
	for _, c := range []struct{ name, block, want string }{
		{"conversation", "{ conversation: always }", `prompt_cache.conversation must be "auto" or "off"`},
		{"ttl", "{ ttl: 30m }", `prompt_cache.ttl must be "5m" or "1h"`},
		{"unknown key", "{ keep_alive: 30m }", `prompt_cache: unknown key "keep_alive"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := loadPromptCache(t, "  a:\n    prompt_cache: "+c.block+"\n")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestMergePromptCache_PerField(t *testing.T) {
	base := &PromptCache{Conversation: "off", TTL: "1h"}
	got := MergePromptCache(base, &PromptCache{Conversation: "auto"})
	if want := (&PromptCache{Conversation: "auto", TTL: "1h"}); !reflect.DeepEqual(got, want) {
		t.Errorf("merged = %+v, want %+v", got, want)
	}
	if got == base {
		t.Error("the merge aliases its base")
	}
	if got := MergePromptCache(nil, &PromptCache{}); got != nil {
		t.Errorf("merging two empty blocks = %+v, want nil", got)
	}
}

func TestMergeAgentDef_CarriesPromptCache(t *testing.T) {
	out := mergeAgentDef(
		AgentDef{PromptCache: &PromptCache{TTL: "1h"}},
		AgentDef{PromptCache: &PromptCache{Conversation: "off"}},
	)
	if want := (&PromptCache{Conversation: "off", TTL: "1h"}); !reflect.DeepEqual(out.PromptCache, want) {
		t.Errorf("merged = %+v, want %+v", out.PromptCache, want)
	}
}
