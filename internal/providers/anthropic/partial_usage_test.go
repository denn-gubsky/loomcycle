package anthropic

import (
	"context"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// TestStream_ReportsMessageStartUsageAsPartial: message_start carries the
// prompt's token counts before any text. A call cut off after it (a cancel, a
// mid-stream error) never reaches message_delta, so the driver hands the
// counts to Request.OnPartialUsage for the caller's estimate.
func TestStream_ReportsMessageStartUsageAsPartial(t *testing.T) {
	frames := []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-x\",\"usage\":{\"input_tokens\":1200,\"cache_creation_input_tokens\":30,\"cache_read_input_tokens\":400,\"output_tokens\":1}}}\n\n",
		"event: content_block_start\ndata: {\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n",
		"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n",
	}
	srv := fakeStream(t, frames)
	defer srv.Close()

	var mu sync.Mutex
	var got []providers.Usage
	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	ch, err := d.Call(context.Background(), providers.Request{
		Model:    "claude-x",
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
	if len(got) != 1 {
		t.Fatalf("partial reports = %d, want 1 (from message_start)", len(got))
	}
	if u := got[0]; u.InputTokens != 1200 || u.CacheCreationTokens != 30 || u.CacheReadTokens != 400 || u.OutputTokens != 1 || u.Model != "claude-x" {
		t.Errorf("partial usage = %+v, want message_start's counts and model", u)
	}
}
