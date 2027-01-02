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

// prompt_eval_count is the whole prompt and prompt_eval_cached_count the part
// reused from the KV cache (RFC IL P0). InputTokens is the remainder.
func TestStreamUsage_CachedTokens(t *testing.T) {
	for _, tc := range []struct {
		name, counts string
		want         providers.Usage
	}{
		{"partly cached", `"prompt_eval_count":7426,"prompt_eval_cached_count":5890,"eval_count":12`, // as qwen3.6 reported it
			providers.Usage{InputTokens: 1536, CacheReadTokens: 5890, OutputTokens: 12}},
		{"a reported 0 is a miss, not an unknown", `"prompt_eval_count":3000,"prompt_eval_cached_count":0,"eval_count":5`,
			providers.Usage{InputTokens: 3000, OutputTokens: 5}},
		{"an Ollama that does not report it leaves the split unknown", `"prompt_eval_count":42,"eval_count":7`,
			providers.Usage{InputTokens: 42, OutputTokens: 7, CacheUnknown: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := doneUsage(t, `{"model":"qwen3","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop",`+tc.counts+`}`)
			if u.InputTokens != tc.want.InputTokens || u.CacheReadTokens != tc.want.CacheReadTokens ||
				u.OutputTokens != tc.want.OutputTokens || u.CacheUnknown != tc.want.CacheUnknown {
				t.Errorf("usage = %+v, want %+v", u, tc.want)
			}
		})
	}
}
