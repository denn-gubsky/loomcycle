package http

import (
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// A reader that passes each peek's next_cursor back sees every message once.
func TestPeekChannel_NextCursorReadsOnFromTheLastMessage(t *testing.T) {
	srv, _, cleanup := channelHoldFixture(t) // yaml "open" is a global channel
	defer cleanup()
	ctx := tenantCtx("acme")
	cursor := ""
	peek := func(limit int) (got []string) {
		t.Helper()
		res, err := srv.PeekChannel(ctx, connector.ChannelPeekRequest{Channel: "open", Scope: "global", FromCursor: cursor, MaxMessages: limit})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range res.Messages {
			got = append(got, string(m.Value))
		}
		cursor = res.NextCursor
		return got
	}
	publish := func(body string) {
		t.Helper()
		if _, err := srv.PublishChannel(ctx, connector.ChannelPublishRequest{Channel: "open", Scope: "global", Payload: json.RawMessage(body)}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(step string, got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: read %v, want %v", step, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: read %v, want %v", step, got, want)
			}
		}
	}
	if check("an empty channel", peek(10)); cursor != "cur_0" {
		t.Errorf("next_cursor of an empty channel = %q, want cur_0", cursor)
	}
	publish("1")
	publish("2")
	publish("3")
	check("the first page", peek(2), "1", "2")
	check("the second page", peek(2), "3")
	at := cursor
	if check("nothing new", peek(2)); cursor != at || cursor == "" {
		t.Errorf("next_cursor with nothing new = %q, want the one asked with, %q", cursor, at)
	}
	publish("4")
	check("a later message", peek(2), "4")
}
