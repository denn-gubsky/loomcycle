package loop

import (
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// promptCacheFor is what a request of the append loop asks the provider to
// cache (RFC IL §3.2): the conversation as well as the system prompt unless
// the agent's block says conversation off (RFC IL Q2: on by default), with the
// block's TTL on every breakpoint.
//
// The stateful loop does not call it. Its requests rebuild the state and the
// observation on every call, so the conversation is new each time and a
// breakpoint at its end would only pay the write premium.
func promptCacheFor(pc *config.PromptCache) providers.PromptCacheOptions {
	out := providers.PromptCacheOptions{Conversation: pc.ConversationOn()}
	if pc != nil && pc.TTL == config.PromptCacheTTL1h {
		out.TTL = config.PromptCacheTTL1h
	}
	return out
}
