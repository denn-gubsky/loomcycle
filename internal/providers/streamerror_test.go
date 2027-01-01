package providers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// endedCtx is a request context that ended for cause.
func endedCtx(cause error) context.Context {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	return ctx
}

// TestStreamError_Classification pins, for each way a stream fails, the class,
// whether it is a rate limit, whether it stalls the model for every run, and
// the status. The text is what a driver really sends: none of it carries the
// "<name> <code>:" prefix the text rules need.
func TestStreamError_Classification(t *testing.T) {
	live := context.Background()
	past, cancel := context.WithDeadline(live, time.Now().Add(-time.Second))
	defer cancel()
	turnCancelled := errors.New("the operator cancelled the turn")

	cases := []struct {
		name      string
		err       *StreamError
		class     ErrorClass
		rateLimit bool
		stalls    bool
		status    int
	}{
		{"overloaded", NewStreamProviderError("anthropic", 529, "overloaded_error: Overloaded"), ErrorClassRetryable, false, false, 529},
		{"rate limited", NewStreamProviderError("anthropic", 429, "rate_limit_error: slow down"), ErrorClassRetryable, true, true, 429},
		{"server error", NewStreamProviderError("anthropic", 500, "api_error: internal"), ErrorClassRetryable, false, true, 500},
		{"bad request", NewStreamProviderError("anthropic", 400, "invalid_request_error: no"), ErrorClassPermanent, false, false, 400},
		{"billing", NewStreamProviderError("anthropic", 402, "billing_error: no"), ErrorClassPermanent, false, false, 402},
		{"model not found", NewStreamProviderError("anthropic", 404, "not_found_error: model"), ErrorClassPermanent, false, true, 404},
		{"model retired", NewStreamProviderError("gemini", 404, "this model is no longer available"), ErrorClassDeprecated, false, true, 404},
		{"unknown provider error", NewStreamProviderError("ollama", 0, "ollama: something"), ErrorClassUnknown, false, true, 0},
		{"truncated", NewStreamTruncated("ollama", "ended without a done frame"), ErrorClassRetryable, false, false, 0},
		{"driver panic", NewStreamPanic("openai"), ErrorClassRetryable, false, false, 0},
		{"reset", NewStreamReadError(live, "openai", io.ErrUnexpectedEOF), ErrorClassRetryable, false, false, 0},
		{"idle", NewStreamReadError(endedCtx(fmt.Errorf("%w for 90s", streamhttp.ErrStreamIdle)), "openai", context.Canceled), ErrorClassRetryable, false, false, 0},
		{"caller cancelled", NewStreamReadError(endedCtx(nil), "openai", context.Canceled), ErrorClassCancelled, false, false, 0},
		{"turn cancelled", NewStreamReadError(endedCtx(turnCancelled), "openai", turnCancelled), ErrorClassCancelled, false, false, 0},
		{"caller deadline", NewStreamReadError(past, "openai", context.DeadlineExceeded), ErrorClassDeadlineExceeded, false, false, 0},
		{"frame over the buffer", NewStreamReadError(live, "openai", bufio.ErrTooLong), ErrorClassUnknown, false, true, 0},
	}
	for _, tc := range cases {
		// The loop and the gateway wrap what they are given.
		for _, err := range []error{tc.err, fmt.Errorf("provider error: %w", tc.err)} {
			t.Run(tc.name, func(t *testing.T) {
				if got := ClassifyError(err); got != tc.class {
					t.Errorf("ClassifyError = %v, want %v", got, tc.class)
				}
				if got := IsRateLimit(err); got != tc.rateLimit {
					t.Errorf("IsRateLimit = %v, want %v", got, tc.rateLimit)
				}
				if got := StallsModel(err); got != tc.stalls {
					t.Errorf("StallsModel = %v, want %v", got, tc.stalls)
				}
				if got := StatusFromError(err); got != tc.status {
					t.Errorf("StatusFromError = %d, want %d", got, tc.status)
				}
			})
		}
	}
}

// TestStreamError_KindOfARead: the read error is the same "context canceled"
// whether the idle timer or the caller ended the request.
func TestStreamError_KindOfARead(t *testing.T) {
	idle := NewStreamReadError(endedCtx(streamhttp.ErrStreamIdle), "p", context.Canceled)
	if idle.Kind != StreamIdle || !errors.Is(idle, streamhttp.ErrStreamIdle) || errors.Is(idle, context.Canceled) {
		t.Errorf("idle = %+v, want kind idle, caused by ErrStreamIdle and by no cancel", idle)
	}
	caller := NewStreamReadError(endedCtx(nil), "p", io.ErrClosedPipe)
	if caller.Kind != StreamTransport || !errors.Is(caller, context.Canceled) {
		t.Errorf("caller = %+v, want kind transport, caused by the cancel", caller)
	}
}

// TestStreamError_EventKeepsTheWireAsItWas: the event says what it said before
// the type existed; the type itself never leaves the process.
func TestStreamError_EventKeepsTheWireAsItWas(t *testing.T) {
	e := NewStreamProviderError("anthropic", 529, "overloaded_error: Overloaded")
	ev := e.Event()
	if ev.Type != EventError || ev.Error != e.Msg || !errors.Is(ev.Err, e) {
		t.Fatalf("event = %+v", ev)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"type":"error","error":"overloaded_error: Overloaded"}`; strings.TrimSpace(string(raw)) != want {
		t.Errorf("wire = %s, want %s", raw, want)
	}
}

// TestCoolsModel: a failure that a later call may not meet rests the model for
// the short cooldown, and never both rests and stalls it (RFC JL D6).
func TestCoolsModel(t *testing.T) {
	live := context.Background()
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"refused 429":    {errors.New("anthropic 429: rate_limit_error"), true},
		"in-stream 429":  {NewStreamProviderError("anthropic", 429, "rate_limit_error: slow down"), true},
		"overloaded":     {NewStreamProviderError("anthropic", 529, "overloaded_error: Overloaded"), true},
		"truncated":      {NewStreamTruncated("ollama", "ended without a done frame"), true},
		"reset, wrapped": {fmt.Errorf("provider error: %w", NewStreamReadError(live, "openai", io.ErrUnexpectedEOF)), true},
		"server error":   {NewStreamProviderError("anthropic", 500, "api_error: internal"), false},
		"refused 500":    {errors.New("anthropic 500: internal"), false},
		"bad request":    {NewStreamProviderError("anthropic", 400, "invalid_request_error: no"), false},
		"cancelled":      {NewStreamReadError(endedCtx(nil), "openai", context.Canceled), false},
	} {
		if got := CoolsModel(tc.err); got != tc.want {
			t.Errorf("%s: CoolsModel = %v, want %v", name, got, tc.want)
		}
	}
}
