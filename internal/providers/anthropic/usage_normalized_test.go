package anthropic

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

func streamDoneUsage(t *testing.T, frames []string) *providers.Usage {
	t.Helper()
	srv := fakeStream(t, frames)
	defer srv.Close()
	d := New("test-key", srv.URL, streamhttp.Options{}, nil)
	ch, err := d.Call(context.Background(), providers.Request{
		Model:    "claude-x",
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

// The prompt's counts come with message_start. message_delta carries cumulative
// ones, or only output_tokens (older API versions, some proxies). Cache writes
// are split by lifetime because the two are priced differently.
func TestStream_UsageFromStartAndDelta(t *testing.T) {
	const splitStart = `{"input_tokens":10,"cache_creation_input_tokens":500,"cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":200},"output_tokens":1}`
	for _, c := range []struct {
		name, start, delta string
		want               providers.Usage
	}{
		{"a delta without cache fields keeps the start's, an unsplit write is a 5m one",
			`{"input_tokens":28,"cache_creation_input_tokens":1900,"cache_read_input_tokens":15600,"output_tokens":1}`,
			`{"output_tokens":42}`,
			providers.Usage{InputTokens: 28, OutputTokens: 42, CacheReadTokens: 15600, CacheCreationTokens: 1900, CacheCreation5m: 1900}},
		{"a delta's own counts win, an explicit 0 too",
			`{"input_tokens":10,"cache_creation_input_tokens":5,"cache_read_input_tokens":6,"output_tokens":1}`,
			`{"input_tokens":11,"cache_creation_input_tokens":0,"cache_read_input_tokens":7,"output_tokens":9}`,
			providers.Usage{InputTokens: 11, OutputTokens: 9, CacheReadTokens: 7}},
		{"the split is read", splitStart, `{"output_tokens":4}`,
			providers.Usage{InputTokens: 10, OutputTokens: 4, CacheCreationTokens: 500, CacheCreation5m: 300, CacheCreationLong: 200}},
		// A new total without a split: the two parts still add up to it, the
		// long one kept as far as it allows.
		{"a total that shrinks above the long part", splitStart, `{"output_tokens":5,"cache_creation_input_tokens":400}`,
			providers.Usage{InputTokens: 10, OutputTokens: 5, CacheCreationTokens: 400, CacheCreation5m: 200, CacheCreationLong: 200}},
		{"a total that shrinks below the long part", splitStart, `{"output_tokens":5,"cache_creation_input_tokens":150}`,
			providers.Usage{InputTokens: 10, OutputTokens: 5, CacheCreationTokens: 150, CacheCreationLong: 150}},
		{"a total that grows", splitStart, `{"output_tokens":5,"cache_creation_input_tokens":700}`,
			providers.Usage{InputTokens: 10, OutputTokens: 5, CacheCreationTokens: 700, CacheCreation5m: 500, CacheCreationLong: 200}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := streamDoneUsage(t, []string{
				`event: message_start` + "\n" + `data: {"type":"message_start","message":{"model":"claude-x","usage":` + c.start + `}}` + "\n\n",
				`event: content_block_delta` + "\n" + `data: {"index":0,"delta":{"type":"text_delta","text":"ok"}}` + "\n\n",
				`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + c.delta + `}` + "\n\n",
				`event: message_stop` + "\n" + `data: {"type":"message_stop"}` + "\n\n",
			})
			c.want.Model, c.want.CredentialSource = "claude-x", "operator"
			if *got != c.want {
				t.Errorf("usage = %+v\nwant    %+v", *got, c.want)
			}
		})
	}
}
