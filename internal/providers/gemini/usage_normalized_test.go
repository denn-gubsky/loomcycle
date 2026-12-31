package gemini

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// TestStream_InputExcludesCachedContentTokens: promptTokenCount includes
// cachedContentTokenCount, so InputTokens is the remainder and the cached
// part is counted once, as a cache read (RFC IL §3.1).
func TestStream_InputExcludesCachedContentTokens(t *testing.T) {
	frames := []string{
		`data: {"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":900,"candidatesTokenCount":4,"cachedContentTokenCount":100}}` + "\n\n",
	}
	srv := fakeStream(t, frames)
	defer srv.Close()
	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	ch, err := d.Call(context.Background(), providers.Request{
		Model:    "gemini-2.0-flash",
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	var u *providers.Usage
	for ev := range ch {
		if ev.Type == providers.EventDone {
			u = ev.Usage
		}
	}
	if u == nil || u.InputTokens != 800 || u.CacheReadTokens != 100 || u.OutputTokens != 4 {
		t.Errorf("usage = %+v, want input 800 (900 - 100 cached), cache_read 100, output 4", u)
	}
}

// TestStream_OutputIncludesThoughts: thinking is billed as output, and
// candidatesTokenCount leaves it out, so OutputTokens is the sum. The partial
// counts a cut call is charged by carry the same figure.
func TestStream_OutputIncludesThoughts(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		want        int
	}{
		{"with thoughts", `{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":120,"totalTokenCount":134}`, 124},
		{"without thoughts", `{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}`, 4},
		{"thoughts only so far", `{"promptTokenCount":10,"thoughtsTokenCount":120,"totalTokenCount":130}`, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := fakeStream(t, []string{
				`data: {"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":` + tc.usage + `}` + "\n\n",
			})
			defer srv.Close()
			d := New("test-key", srv.URL, streamhttp.Options{}, nil)
			var partial providers.Usage
			ch, err := d.Call(context.Background(), providers.Request{
				Model:          "gemini-2.5-flash",
				Messages:       []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
				OnPartialUsage: func(u providers.Usage) { partial = u },
			})
			if err != nil {
				t.Fatalf("Call: %v", err)
			}
			var u *providers.Usage
			for ev := range ch {
				if ev.Type == providers.EventDone {
					u = ev.Usage
				}
			}
			if u == nil || u.OutputTokens != tc.want || u.InputTokens != 10 {
				t.Errorf("usage = %+v, want input 10, output %d", u, tc.want)
			}
			if partial.OutputTokens != tc.want {
				t.Errorf("partial output = %d, want %d", partial.OutputTokens, tc.want)
			}
		})
	}
}
