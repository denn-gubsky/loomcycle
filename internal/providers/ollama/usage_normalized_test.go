package ollama

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

func doneUsage(t *testing.T, doneFrame string) *providers.Usage {
	t.Helper()
	srv := fakeStream(t, []string{
		`{"model":"qwen3","message":{"role":"assistant","content":"ok"},"done":false}` + "\n",
		doneFrame + "\n",
	})
	defer srv.Close()
	d := New("", "", srv.URL, streamhttp.Options{}, nil)
	ch, err := d.Call(context.Background(), providers.Request{
		Model:    "qwen3",
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	var u *providers.Usage
	for ev := range ch {
		switch ev.Type {
		case providers.EventDone:
			u = ev.Usage
		case providers.EventError:
			t.Fatalf("unexpected error: %s", ev.Error)
		}
	}
	if u == nil {
		t.Fatal("done event carried no usage")
	}
	return u
}

// TestStreamUsage_InputExcludesPromptEvalCachedCount: prompt_eval_count is
// the whole prompt and prompt_eval_cached_count the part reused from the KV
// cache (RFC IL P0, qwen3.6: 5,890 of 7,426). InputTokens is the remainder.
func TestStreamUsage_InputExcludesPromptEvalCachedCount(t *testing.T) {
	u := doneUsage(t, `{"model":"qwen3","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":7426,"prompt_eval_cached_count":5890,"eval_count":12}`)
	if u.InputTokens != 1536 || u.CacheReadTokens != 5890 || u.OutputTokens != 12 || u.CacheUnknown {
		t.Errorf("usage = %+v, want input 1536 (7426 - 5890), cache_read 5890, output 12, cache known", u)
	}
}

// TestStreamUsage_ZeroCachedCountIsKnownMiss: a reported 0 is a miss, not
// an unknown.
func TestStreamUsage_ZeroCachedCountIsKnownMiss(t *testing.T) {
	u := doneUsage(t, `{"model":"qwen3","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":3000,"prompt_eval_cached_count":0,"eval_count":5}`)
	if u.InputTokens != 3000 || u.CacheReadTokens != 0 || u.CacheUnknown {
		t.Errorf("usage = %+v, want input 3000, cache_read 0, cache known", u)
	}
}

// TestStreamUsage_AbsentCachedCountMarksCacheUnknown: an Ollama that does
// not report prompt_eval_cached_count leaves the whole prompt as input and
// says the cache split is unknown, rather than reporting 0 cached.
func TestStreamUsage_AbsentCachedCountMarksCacheUnknown(t *testing.T) {
	u := doneUsage(t, `{"model":"qwen3","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":42,"eval_count":7}`)
	if u.InputTokens != 42 || u.CacheReadTokens != 0 || !u.CacheUnknown {
		t.Errorf("usage = %+v, want input 42, cache_read 0, cache_unknown", u)
	}
}
