package grpc

import (
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// A hook's decision reaches gRPC clients with its payload, and only on its own
// event type.
func TestEventToProto_CarriesTheHookDecision(t *testing.T) {
	out := eventToProto(providers.Event{Type: providers.EventHookDecision, HookDecision: &providers.HookDecisionInfo{
		Hook: "sec/pin", Phase: "pre", ToolUseID: "c1", ToolName: "WebFetch",
		Decision: "rewrite_input", UpdatedInput: json.RawMessage(`{"url":"https://safe/"}`),
	}})
	hd := out.GetHookDecision()
	if out.GetType() != "hook_decision" || hd.GetHook() != "sec/pin" || hd.GetDecision() != "rewrite_input" ||
		string(hd.GetUpdatedInput()) != `{"url":"https://safe/"}` || hd.GetToolUseId() != "c1" {
		t.Errorf("proto = %+v", out)
	}
	if eventToProto(providers.Event{Type: providers.EventText, Text: "x"}).GetHookDecision() != nil {
		t.Error("a text frame carries a hook decision")
	}
}

// A hook's hold reaches gRPC clients naming the hook, so they can tell it from
// a hold review arming took.
func TestEventToProto_ARunHeldByAHookNamesIt(t *testing.T) {
	out := eventToProto(providers.Event{Type: providers.EventAwaitingReview,
		AwaitingReview: &providers.AwaitingReviewEventInfo{SinceTurn: 1, Round: 1, HeldBy: "ops/hold"}})
	if out.GetAwaitingReview().GetHeldBy() != "ops/hold" {
		t.Errorf("proto = %+v", out.GetAwaitingReview())
	}
}

// A channel hook's decision names the message it decided on, over gRPC too.
func TestEventToProto_CarriesAChannelHookDecision(t *testing.T) {
	hd := eventToProto(providers.Event{Type: providers.EventHookDecision, HookDecision: &providers.HookDecisionInfo{
		Hook: "channel:inbox/screen", Phase: "channel_publish", Channel: "inbox", MessageID: "m1", Decision: "drop", Reason: "spam",
	}}).GetHookDecision()
	if hd.GetChannel() != "inbox" || hd.GetMessageId() != "m1" || hd.GetDecision() != "drop" || hd.GetReason() != "spam" {
		t.Fatalf("got %+v", hd)
	}
}
