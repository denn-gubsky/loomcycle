package loop

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A model call that breaks after its stream opened is answered as one Call()
// refused is: same-provider retries, then the fallback, then the run's
// failure. These tests drive both loops with the errors real drivers send.

// brokenStream is a call that streams part of an answer and then ends with
// err; with a nil err it just closes.
func brokenStream(err *providers.StreamError) []providers.Event {
	out := []providers.Event{
		{Type: providers.EventThinking, Text: "hmm"},
		{Type: providers.EventText, Text: "partial "},
	}
	if err != nil {
		out = append(out, err.Event())
	}
	return out
}

func idleError() *providers.StreamError {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(streamhttp.ErrStreamIdle)
	return providers.NewStreamReadError(ctx, "first", context.Canceled)
}

// streamFailures are the ways an opened stream fails that another try may not.
func streamFailures() map[string]*providers.StreamError {
	return map[string]*providers.StreamError{
		"idle":       idleError(),
		"transport":  providers.NewStreamReadError(context.Background(), "first", errors.New("connection reset by peer")),
		"truncated":  providers.NewStreamTruncated("first", "the stream ended without message_stop"),
		"overloaded": providers.NewStreamProviderError("first", 529, "overloaded_error: Overloaded"),
		"closed":     nil,
	}
}

// emitStateResponse is a stateful step that ends the turn.
func emitStateResponse() []providers.Event {
	return []providers.Event{
		{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "e1", Name: emitStateToolName, Input: []byte(`{"patch":{},"done":true,"final":"whole"}`)}},
		{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1, Model: "m"}},
	}
}

// recoveryLoop is one of the two loops with its own good answer.
type recoveryLoop struct {
	name string
	good []providers.Event
	set  func(*RunOptions)
}

func recoveryLoops() []recoveryLoop {
	return []recoveryLoop{
		{"append", []providers.Event{
			{Type: providers.EventText, Text: "whole"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1, Model: "m"}},
		}, func(*RunOptions) {}},
		{"stateful", emitStateResponse(), func(o *RunOptions) {
			o.Dispatcher = tools.NewDispatcher(nil)
			o.Segments = statefulTaskSegs()
			o.Context = statefulCtx(nil)
		}},
	}
}

func forEachLoop(t *testing.T, run func(t *testing.T, l recoveryLoop)) {
	for _, l := range recoveryLoops() {
		t.Run(l.name, func(t *testing.T) { run(t, l) })
	}
}

func TestStreamRecovery_ABrokenStreamIsRetriedThenFallsBack(t *testing.T) {
	forEachLoop(t, func(t *testing.T, l recoveryLoop) {
		for name, serr := range streamFailures() {
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					first := &tieredProvider{id: "first"}
					for range 20 {
						first.responses = append(first.responses, brokenStream(serr))
					}
					second := &tieredProvider{id: "second", responses: [][]providers.Event{l.good}}
					var cooled, stalled int
					opts := RunOptions{
						Provider: first, Model: "m", MaxSameProviderRetries: 2,
						// One iteration: neither the retries nor the fallback may use it up.
						MaxIterations:   1,
						MarkRateLimited: func(string, string, time.Duration) { cooled++ },
						MarkStalled:     func(string, string, string) { stalled++ },
						FallbackPolicy:  FallbackPolicy{Enabled: true, MaxAttempts: 3},
						ReResolve: func(context.Context, string, string, error) (providers.Provider, string, string, error) {
							return second, "m2", "", nil
						},
					}
					l.set(&opts)
					res, err, events := runRecording(t, context.Background(), opts)
					if err != nil {
						t.Fatalf("run: %v, want the fallback to finish it", err)
					}
					if first.calls != 3 || second.calls != 1 {
						t.Errorf("calls = %d then %d, want 3 (one and two retries) then 1", first.calls, second.calls)
					}
					if res.FinalText != "whole" {
						t.Errorf("final text = %q, want only the whole answer", res.FinalText)
					}
					if n := countEvents(events, providers.EventRetry); n != 2 {
						t.Errorf("retry events = %d, want 2", n)
					}
					if cooled != 1 || stalled != 0 {
						t.Errorf("cooled %d stalled %d, want one cooldown and no stall", cooled, stalled)
					}
				})
			})
		}
	})
}

// TestStreamRecovery_AnAcceptedTurnGivesTheRetriesBack: the count is of
// consecutive failures, so it starts over once a turn is accepted.
func TestStreamRecovery_AnAcceptedTurnGivesTheRetriesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cut := brokenStream(providers.NewStreamTruncated("first", "cut"))
		prov := &tieredProvider{id: "first", responses: [][]providers.Event{
			cut,
			{
				{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "t1", Name: "Noop", Input: []byte(`{}`)}},
				{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1, Model: "m"}},
			},
			cut,
			successResponse(),
		}}
		ts := []tools.Tool{noopTool{}}
		res, err, _ := runRecording(t, context.Background(), RunOptions{
			Provider: prov, Model: "m", MaxSameProviderRetries: 1, Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		})
		if err != nil || res.StopReason != "end_turn" {
			t.Fatalf("run: %v (stop %q), want each turn to have its own retry", err, res.StopReason)
		}
	})
}

// TestStreamRecovery_WithNoRetryNorFallbackTheRunFails: the defaults. One
// call, and a failure rather than a completed run with half an answer.
func TestStreamRecovery_WithNoRetryNorFallbackTheRunFails(t *testing.T) {
	forEachLoop(t, func(t *testing.T, l recoveryLoop) {
		for name, serr := range streamFailures() {
			t.Run(name, func(t *testing.T) {
				first := &tieredProvider{id: "first", responses: [][]providers.Event{brokenStream(serr), l.good}}
				opts := RunOptions{Provider: first, Model: "m"}
				l.set(&opts)
				res, err, events := runRecording(t, context.Background(), opts)
				if err == nil || res.StopReason != "error" {
					t.Fatalf("run ended %q, err %v; want it failed", res.StopReason, err)
				}
				var se *providers.StreamError
				if !errors.As(err, &se) {
					t.Errorf("err = %T %v, want the typed error kept", err, err)
				}
				if first.calls != 1 {
					t.Errorf("calls = %d, want 1", first.calls)
				}
				last := events[len(events)-1]
				if last.Type != providers.EventError {
					t.Fatalf("last event = %s, want error", last.Type)
				}
				if last.ErrorInfo == nil || !last.ErrorInfo.Retryable {
					t.Errorf("error_info = %+v, want a retryable classification", last.ErrorInfo)
				}
			})
		}
	})
}

// TestStreamRecovery_APinnedRunDoesNotFallBack: pin-after-success still holds
// after the first turn, for a stream that broke as for a refused call.
func TestStreamRecovery_APinnedRunDoesNotFallBack(t *testing.T) {
	prov := &tieredProvider{id: "first", responses: [][]providers.Event{
		{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "t1", Name: "Noop", Input: []byte(`{}`)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1, Model: "m"}},
		},
		brokenStream(providers.NewStreamTruncated("first", "cut")),
	}}
	ts := []tools.Tool{noopTool{}}
	_, err, events := runRecording(t, context.Background(), RunOptions{
		Provider: prov, Model: "m", Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		FallbackPolicy: FallbackPolicy{Enabled: true, MaxAttempts: 3, PinAfterSuccess: true},
		ReResolve: func(context.Context, string, string, error) (providers.Provider, string, string, error) {
			t.Error("re-resolved a pinned run")
			return nil, "", "", errors.New("unexpected")
		},
	})
	if err == nil {
		t.Fatal("run succeeded, want the cut answer to fail it")
	}
	if n := countEvents(events, providers.EventFallbackSuppressed); n != 1 {
		t.Errorf("fallback_suppressed events = %d, want 1", n)
	}
}

// TestSideCall_AStreamErrorKeepsItsType: the summary reader hands on what the
// driver said, not its text.
func TestSideCall_AStreamErrorKeepsItsType(t *testing.T) {
	for name, serr := range streamFailures() {
		t.Run(name, func(t *testing.T) {
			prov := &tieredProvider{id: "first", responses: [][]providers.Event{brokenStream(serr)}}
			_, err := runSideCall(context.Background(), prov, providers.Request{Model: "m"})
			if providers.ClassifyError(err) != providers.ErrorClassRetryable {
				t.Errorf("err = %v, class %v, want retryable", err, providers.ClassifyError(err))
			}
		})
	}
}
