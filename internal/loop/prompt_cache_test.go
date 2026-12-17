package loop

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func firstRequest(t *testing.T, pc *config.PromptCache) providers.Request {
	t.Helper()
	prov := &scriptedProvider{}
	_, _ = Run(t.Context(), RunOptions{
		Provider:        prov,
		Model:           "x",
		Dispatcher:      tools.NewDispatcher(nil),
		Segments:        userSeg("go"),
		MaxIterations:   1,
		ToolParallelism: 8,
		PromptCache:     pc,
	})
	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.requests) == 0 {
		t.Fatal("provider received no request")
	}
	return prov.requests[0]
}

// RFC IL Q2: an agent without the block has its conversation cached.
func TestRun_PromptCacheDefaultsToConversationOn(t *testing.T) {
	if got, want := firstRequest(t, nil).PromptCache, (providers.PromptCacheOptions{Conversation: true}); got != want {
		t.Errorf("req.PromptCache = %+v, want %+v", got, want)
	}
}

func TestRun_PromptCacheBlockReachesRequest(t *testing.T) {
	for _, c := range []struct {
		pc   *config.PromptCache
		want providers.PromptCacheOptions
	}{
		{&config.PromptCache{Conversation: "off"}, providers.PromptCacheOptions{}},
		{&config.PromptCache{Conversation: "auto", TTL: "1h"}, providers.PromptCacheOptions{Conversation: true, TTL: "1h"}},
		{&config.PromptCache{TTL: "5m"}, providers.PromptCacheOptions{Conversation: true}},
	} {
		if got := firstRequest(t, c.pc).PromptCache; got != c.want {
			t.Errorf("block %+v: req.PromptCache = %+v, want %+v", c.pc, got, c.want)
		}
	}
}
