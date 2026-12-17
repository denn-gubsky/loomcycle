package gemini

import (
	"context"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// TestStream_ReportsChunkUsageAsPartial: Gemini puts usageMetadata on the
// chunks of a stream, not only the last. Each one is handed to
// Request.OnPartialUsage, so a call cut off before the stream ends still
// leaves the caller the provider's own count.
func TestStream_ReportsChunkUsageAsPartial(t *testing.T) {
	frames := []string{
		`data: {"candidates":[{"content":{"parts":[{"text":"hello "}],"role":"model"}}],"usageMetadata":{"promptTokenCount":900,"candidatesTokenCount":2,"cachedContentTokenCount":100}}` + "\n\n",
		`data: {"candidates":[{"content":{"parts":[{"text":"world"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":900,"candidatesTokenCount":4,"cachedContentTokenCount":100}}` + "\n\n",
	}
	srv := fakeStream(t, frames)
	defer srv.Close()

	var mu sync.Mutex
	var got []providers.Usage
	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	ch, err := d.Call(context.Background(), providers.Request{
		Model:    "gemini-2.0-flash",
		Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
		OnPartialUsage: func(u providers.Usage) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, u)
		},
	})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	for range ch {
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("partial reports = %d, want one per chunk that carried usage (2)", len(got))
	}
	if u := got[0]; u.InputTokens != 800 || u.OutputTokens != 2 || u.CacheReadTokens != 100 {
		t.Errorf("first partial = %+v, want the first chunk's counts (input without the cached 100)", u)
	}
}
