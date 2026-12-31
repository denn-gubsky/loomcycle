package grpc

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// TestEventToProto_AVoidedAttemptIsTold: a gRPC client learns, as an SSE one
// does, that what the failed call had streamed is void — whether the turn goes
// to the same provider again or to the next.
func TestEventToProto_AVoidedAttemptIsTold(t *testing.T) {
	r := eventToProto(providers.Event{Type: providers.EventRetry, Retry: &providers.RetryInfo{Provider: "p", DiscardsAttempt: true}})
	if !r.GetRetry().GetDiscardsAttempt() {
		t.Error("retry lost discards_attempt")
	}
	fb := eventToProto(providers.Event{Type: providers.EventProviderFallback, Fallback: &providers.FallbackInfo{
		FailedProvider: "a", FailedModel: "m", NewProvider: "b", NewModel: "n", Attempt: 2,
		UserTier: "high", Reason: "retryable", CauseError: "cut", DiscardsAttempt: true,
	}}).GetFallback()
	if fb.GetFailedProvider() != "a" || fb.GetFailedModel() != "m" || fb.GetNewProvider() != "b" || fb.GetNewModel() != "n" ||
		fb.GetAttempt() != 2 || fb.GetUserTier() != "high" || fb.GetReason() != "retryable" || fb.GetCauseError() != "cut" || !fb.GetDiscardsAttempt() {
		t.Errorf("fallback = %+v, want every field carried", fb)
	}
	if eventToProto(providers.Event{Type: providers.EventText}).GetFallback() != nil {
		t.Error("a text event carries a fallback payload")
	}
}
