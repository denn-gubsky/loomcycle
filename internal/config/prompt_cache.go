package config

import (
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"
)

// prompt_cache.go — the per-agent `prompt_cache:` block (RFC IL §3.5).

// The values PromptCache.Conversation and PromptCache.TTL accept. An empty
// field is unset: conversation auto, ttl 5m.
const (
	PromptCacheConversationAuto = "auto"
	PromptCacheConversationOff  = "off"
	PromptCacheTTL5m            = "5m"
	PromptCacheTTL1h            = "1h"
)

// PromptCache is an agent's `prompt_cache:` block: how the provider is asked to
// cache the run's prompt. It changes what a run costs, not what the model
// answers, so it is not content-identifying (RFC IL Q7): two agents that differ
// only here hash alike.
//
// Ollama's keep_alive belongs to this block too (RFC IL §3.4); it arrives with
// the phase that sends it, so an operator never sets a field that does nothing.
type PromptCache struct {
	// Conversation is auto (unset: on for every agent, RFC IL Q2) or off.
	// auto places breakpoints at the end of the conversation, and a lookback
	// one inside a wide turn, so each call reads the earlier turns from cache.
	// off asks for the system prompt alone, as before RFC IL.
	Conversation string `json:"conversation,omitempty" yaml:"conversation,omitempty"`
	// TTL is how long Anthropic keeps what a call writes: 5m (unset) or 1h.
	// With 1h every breakpoint the driver places is 1h: the API wants longer
	// TTLs before shorter ones, and one value cannot get that wrong.
	TTL string `json:"ttl,omitempty" yaml:"ttl,omitempty"`
}

// IsZero reports whether nothing is set.
func (p *PromptCache) IsZero() bool {
	return p == nil || (p.Conversation == "" && p.TTL == "")
}

// Clone copies the block.
func (p *PromptCache) Clone() *PromptCache {
	if p == nil {
		return nil
	}
	out := *p
	return &out
}

// ConversationOn reports whether the conversation breakpoints are placed:
// everything but an explicit off, so an agent without the block gets them.
func (p *PromptCache) ConversationOn() bool {
	return p == nil || p.Conversation != PromptCacheConversationOff
}

// MergePromptCache overlays over onto base per field: a set field in over wins,
// an unset one keeps base. nil when both are empty; never aliases.
func MergePromptCache(base, over *PromptCache) *PromptCache {
	if base.IsZero() && over.IsZero() {
		return nil
	}
	out := base.Clone()
	if out == nil {
		out = &PromptCache{}
	}
	if over == nil {
		return out
	}
	if over.Conversation != "" {
		out.Conversation = over.Conversation
	}
	if over.TTL != "" {
		out.TTL = over.TTL
	}
	return out
}

// Validate checks the block's own values.
func (p *PromptCache) Validate() error {
	if p == nil {
		return nil
	}
	switch p.Conversation {
	case "", PromptCacheConversationAuto, PromptCacheConversationOff:
	default:
		return fmt.Errorf("prompt_cache.conversation must be %q or %q, got %q",
			PromptCacheConversationAuto, PromptCacheConversationOff, p.Conversation)
	}
	switch p.TTL {
	case "", PromptCacheTTL5m, PromptCacheTTL1h:
	default:
		return fmt.Errorf("prompt_cache.ttl must be %q or %q, got %q", PromptCacheTTL5m, PromptCacheTTL1h, p.TTL)
	}
	return nil
}

// UnmarshalYAML refuses a key the block does not have, so a misspelt one (or
// keep_alive before the phase that sends it) is an error, not a silent no-op.
func (p *PromptCache) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "prompt_cache", nil, reflect.TypeOf(*p)); err != nil {
		return err
	}
	type plain PromptCache
	return n.Decode((*plain)(p))
}
