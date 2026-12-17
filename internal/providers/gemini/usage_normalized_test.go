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
