package openai

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// streamUsage runs one call against a fake stream that ends with the given
// usage object and returns the usage on the done event.
func streamUsage(t *testing.T, usageJSON string) *providers.Usage {
	t.Helper()
	frames := []string{
		`data: {"choices":[{"index":0,"delta":{"content":"ok"}}]}` + "\n\n",
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		`data: {"choices":[],"usage":` + usageJSON + `}` + "\n\n",
		"data: [DONE]\n\n",
	}
	srv := fakeStream(t, frames)
	defer srv.Close()
	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	ch, err := d.Call(context.Background(), providers.Request{
		Model:    "gpt-4o-mini",
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	var done *providers.Usage
	for ev := range ch {
		switch ev.Type {
		case providers.EventDone:
			done = ev.Usage
		case providers.EventError:
			t.Fatalf("unexpected error: %s", ev.Error)
		}
	}
	if done == nil {
		t.Fatal("done event carried no usage")
	}
	return done
}

// prompt_tokens includes the cached and the written tokens, so InputTokens is
// the rest: each token is counted once (RFC IL §3.1).
func TestStreamUsage_SplitsThePromptByCache(t *testing.T) {
	for _, c := range []struct {
		name, usage string
		want        providers.Usage
	}{
		{"cached tokens come out of the input",
			`{"prompt_tokens":42,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":10}}`,
			providers.Usage{InputTokens: 32, CacheReadTokens: 10, OutputTokens: 7}},
		// As DeepSeek answered in the RFC IL P0 measurement.
		{"DeepSeek's own hit and miss counts win",
			`{"completion_tokens":16,"prompt_cache_hit_tokens":18432,"prompt_cache_miss_tokens":1361,"prompt_tokens":19793,"prompt_tokens_details":{"cached_tokens":18432}}`,
			providers.Usage{InputTokens: 1361, CacheReadTokens: 18432, OutputTokens: 16}},
		{"more cached than prompt is no negative input",
			`{"prompt_tokens":5,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":9}}`,
			providers.Usage{CacheReadTokens: 9, OutputTokens: 1}},
		// Not measured live (RFC IL §8), so read from either place.
		{"cache writes inside the details",
			`{"prompt_tokens":100,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":40,"cache_write_tokens":25}}`,
			providers.Usage{InputTokens: 35, CacheReadTokens: 40, CacheCreationTokens: 25, CacheCreation5m: 25, OutputTokens: 3}},
		{"cache writes beside them",
			`{"prompt_tokens":100,"completion_tokens":3,"cache_write_tokens":25,"prompt_tokens_details":{"cached_tokens":40}}`,
			providers.Usage{InputTokens: 35, CacheReadTokens: 40, CacheCreationTokens: 25, CacheCreation5m: 25, OutputTokens: 3}},
		// vLLM, llama.cpp.
		{"a server that reports no cache detail",
			`{"prompt_tokens":50,"completion_tokens":2}`,
			providers.Usage{InputTokens: 50, OutputTokens: 2}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.want.CredentialSource = "operator"
			if got := streamUsage(t, c.usage); *got != c.want {
				t.Errorf("usage = %+v\nwant    %+v", *got, c.want)
			}
		})
	}
}
