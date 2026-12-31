package anthropic

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// Either finish marker alone ends an answer: a gateway may send only one. The
// recorded cases, which carry both, are in the conformance package.
func TestStream_EitherFinishMarkerEndsTheAnswer(t *testing.T) {
	const (
		text = "event: content_block_start\ndata: {\"content_block\":{\"type\":\"text\"}}\n\n" +
			"event: content_block_delta\ndata: {\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
			"event: content_block_stop\ndata: {}\n\n"
		tool = "event: content_block_start\ndata: {\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"Read\"}}\n\n" +
			"event: content_block_stop\ndata: {}\n\n"
		reason = "event: message_delta\ndata: {\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"
		stop   = "event: message_stop\ndata: {}\n\n"
	)
	for _, c := range []struct {
		name, body, want string
	}{
		{"stop_reason only", text + reason, "end_turn"},
		{"message_stop only", text + stop, "end_turn"},
		{"message_stop only, after a tool call", tool + stop, "tool_use"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := fakeStream(t, []string{c.body})
			defer srv.Close()
			ch, err := New("test-key", srv.URL, streamhttp.Options{}, nil).Call(context.Background(), providers.Request{
				Model:    "claude-sonnet-4-6",
				Messages: []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "hi"}}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var last providers.Event
			for ev := range ch {
				last = ev
			}
			if last.Type != providers.EventDone || last.StopReason != c.want {
				t.Errorf("ended with %s %q %q, want done %q", last.Type, last.StopReason, last.Error, c.want)
			}
		})
	}
}
