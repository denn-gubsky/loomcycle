package grpc

import (
	"reflect"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/config"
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

func TestContextFromProto_CarriesEveryEvictField(t *testing.T) {
	// Through the wire, so a field the stubs do not know would be lost here.
	raw, err := proto.Marshal(&loomcyclepb.Context{Evict: &loomcyclepb.ContextEvict{
		ToolResults: &loomcyclepb.ContextEvictToolResults{
			OlderThanCalls: proto.Int32(12), MinChars: proto.Int32(0), KeepLast: proto.Int32(0),
			ExcludeTools: []string{"Path", "Document.query_documents"},
		},
		Duplicates:        proto.Bool(false),
		DuplicatesChanged: proto.Bool(true),
		DuplicatesTools:   []string{"mcp__x__plan_get", "-Read"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var in loomcyclepb.Context
	if err := proto.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	older, zero, off, on := 12, 0, false, true
	want := &config.ContextEvict{
		ToolResults: &config.ContextEvictToolResults{
			OlderThanCalls: &older, MinChars: &zero, KeepLast: &zero,
			ExcludeTools: []string{"Path", "Document.query_documents"},
		},
		Duplicates:        &off,
		DuplicatesChanged: &on,
		DuplicatesTools:   []string{"mcp__x__plan_get", "-Read"},
	}
	if got := contextFromProto(&in).Evict; !reflect.DeepEqual(got, want) {
		t.Errorf("evict mapped to %+v (tool_results %+v), want %+v", got, got.ToolResults, want)
	}
}

func TestContextFromProto_EmptyEvictToolResultsTurnsThePolicyOn(t *testing.T) {
	got := contextFromProto(&loomcyclepb.Context{Evict: &loomcyclepb.ContextEvict{}}).Evict
	if !reflect.DeepEqual(got, &config.ContextEvict{}) {
		t.Errorf("empty evict mapped to %+v, want every field unset", got)
	}
	// Empty lists are "not given": nil, or the merge would clear the agent's own.
	got = contextFromProto(&loomcyclepb.Context{Evict: &loomcyclepb.ContextEvict{
		ToolResults:     &loomcyclepb.ContextEvictToolResults{ExcludeTools: []string{}},
		DuplicatesTools: []string{},
	}}).Evict
	if want := (&config.ContextEvict{ToolResults: &config.ContextEvictToolResults{}}); !reflect.DeepEqual(got, want) {
		t.Errorf("empty tool_results mapped to %+v (tool_results %+v), want an empty block", got, got.ToolResults)
	}
}
