package grpc

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// RFC HL: a channel frame carries its fields over gRPC, the listener ones
// included. Before it a gRPC client saw channel_delivery with only its type.
func TestEventToProto_CarriesTheChannelPayload(t *testing.T) {
	got := eventToProto(providers.Event{Type: providers.EventChannelDelivery, Channel: &providers.ChannelEventInfo{
		Channel: "app/events", MessageID: "m1", Scope: "user", ScopeID: "alice", PayloadBytes: 9,
		PayloadPreview: `{"a":1}`, Cursor: "c1", Listener: true, Wake: true,
	}}).GetChannel()
	if got == nil {
		t.Fatal("channel_delivery frame has no channel payload")
	}
	if got.GetChannel() != "app/events" || got.GetMessageId() != "m1" || got.GetScope() != "user" || got.GetScopeId() != "alice" ||
		got.GetPayloadBytes() != 9 || got.GetPayloadPreview() != `{"a":1}` || got.GetCursor() != "c1" || !got.GetListener() || !got.GetWake() {
		t.Errorf("channel payload = %+v", got)
	}
	if eventToProto(providers.Event{Type: providers.EventText, Text: "x"}).GetChannel() != nil {
		t.Error("a text frame carries a channel payload")
	}
}
