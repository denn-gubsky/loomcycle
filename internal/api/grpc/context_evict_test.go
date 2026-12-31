package grpc

import (
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/providers"
)

func TestEventToProto_CarriesContextEvictPayload(t *testing.T) {
	got := eventToProto(providers.Event{
		Type: providers.EventContextEvict,
		ContextEvict: &providers.ContextEvictEventInfo{
			Phase: providers.ContextEvictRequested, ToolUseIDs: []string{"toolu_1", "toolu_2"},
			Reason: "no longer needed", Trigger: "self", Now: true, FreedChars: 12345,
		},
	})
	ce := got.GetContextEvict()
	if got.GetType() != "context_evict" || ce == nil {
		t.Fatalf("type = %q, context_evict = %v", got.GetType(), ce)
	}
	if ce.GetPhase() != "requested" || !slices.Equal(ce.GetToolUseIds(), []string{"toolu_1", "toolu_2"}) ||
		ce.GetReason() != "no longer needed" || ce.GetTrigger() != "self" || !ce.GetNow() || ce.GetFreedChars() != 12345 {
		t.Errorf("payload = %v", ce)
	}
	if eventToProto(providers.Event{Type: providers.EventText}).GetContextEvict() != nil {
		t.Error("an event without the payload carries context_evict")
	}
}

func TestContextFromProto_EmptyEvictBlockGrants(t *testing.T) {
	if got := contextFromProto(&loomcyclepb.Context{}); got.Evict != nil {
		t.Errorf("absent evict mapped to %+v, want nil", got.Evict)
	}
	got := contextFromProto(&loomcyclepb.Context{Evict: &loomcyclepb.ContextEvict{}})
	if got.Evict == nil || got.Evict.Apply != nil {
		t.Errorf("empty evict mapped to %+v, want an empty block", got.Evict)
	}
	apply := "now"
	got = contextFromProto(&loomcyclepb.Context{Evict: &loomcyclepb.ContextEvict{Apply: &apply}})
	if got.Evict == nil || got.Evict.Apply == nil || *got.Evict.Apply != "now" {
		t.Errorf("evict.apply mapped to %+v, want now", got.Evict)
	}
}
