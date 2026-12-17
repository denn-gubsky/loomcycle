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

// TestStreamUsage_InputExcludesCachedTokens: prompt_tokens INCLUDES
// prompt_tokens_details.cached_tokens, so InputTokens is the remainder and
// the cached part is counted once, as a cache read (RFC IL §3.1).
func TestStreamUsage_InputExcludesCachedTokens(t *testing.T) {
	u := streamUsage(t, `{"prompt_tokens":42,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":10}}`)
	if u.InputTokens != 32 || u.CacheReadTokens != 10 || u.OutputTokens != 7 || u.CacheCreationTokens != 0 {
		t.Errorf("usage = %+v, want input 32 (42 - 10 cached), cache_read 10, output 7", u)
	}
	if u.CacheUnknown {
		t.Error("cache_unknown set, but the provider reported the cached count")
	}
}

// TestStreamUsage_DeepSeekHitMissCountsWin: the usage DeepSeek returned in
// the RFC IL P0 measurement. Its own hit/miss counts are preferred, and the
// prompt total is not counted twice.
func TestStreamUsage_DeepSeekHitMissCountsWin(t *testing.T) {
	u := streamUsage(t, `{"completion_tokens":16,"prompt_cache_hit_tokens":18432,"prompt_cache_miss_tokens":1361,"prompt_tokens":19793,"prompt_tokens_details":{"cached_tokens":18432}}`)
	if u.InputTokens != 1361 || u.CacheReadTokens != 18432 || u.OutputTokens != 16 {
		t.Errorf("usage = %+v, want input 1361 (miss), cache_read 18432 (hit), output 16", u)
	}
	if total := u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens; total != 19793 {
		t.Errorf("prompt total = %d, want prompt_tokens 19793", total)
	}
}

// TestStreamUsage_CachedAboveTotalClampsInputAtZero: a server reporting more
// cached tokens than prompt tokens must not produce negative input.
func TestStreamUsage_CachedAboveTotalClampsInputAtZero(t *testing.T) {
	u := streamUsage(t, `{"prompt_tokens":5,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":9}}`)
	if u.InputTokens != 0 || u.CacheReadTokens != 9 {
		t.Errorf("usage = %+v, want input 0 (clamped), cache_read 9", u)
	}
}

// TestStreamUsage_CacheWriteTokensReadFromEitherPlace: cache_write_tokens is
// not measured live (RFC IL §8), so it is accepted inside
// prompt_tokens_details or at the top of usage, and comes out of the prompt
// total like the cached read.
func TestStreamUsage_CacheWriteTokensReadFromEitherPlace(t *testing.T) {
	cases := map[string]string{
		"nested":    `{"prompt_tokens":100,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":40,"cache_write_tokens":25}}`,
		"top level": `{"prompt_tokens":100,"completion_tokens":3,"cache_write_tokens":25,"prompt_tokens_details":{"cached_tokens":40}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			u := streamUsage(t, body)
			if u.InputTokens != 35 || u.CacheReadTokens != 40 || u.CacheCreationTokens != 25 || u.CacheCreation5m != 25 || u.CacheCreationLong != 0 {
				t.Errorf("usage = %+v, want input 35, cache_read 40, cache_write 25 (all in the 5m bucket)", u)
			}
		})
	}
}

// TestStreamUsage_NoCacheDetailsKeepsWholePrompt: a compatible base that
// reports no cache detail (vLLM, llama.cpp) bills the whole prompt as input.
func TestStreamUsage_NoCacheDetailsKeepsWholePrompt(t *testing.T) {
	u := streamUsage(t, `{"prompt_tokens":50,"completion_tokens":2}`)
	if u.InputTokens != 50 || u.CacheReadTokens != 0 || u.CacheCreationTokens != 0 {
		t.Errorf("usage = %+v, want input 50 and no cache buckets", u)
	}
}
