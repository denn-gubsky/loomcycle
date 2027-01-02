package loop

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/attempts"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/anthropic"
	"github.com/denn-gubsky/loomcycle/internal/providers/conformance"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/deepseek"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/gemini"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/llamacpp"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/ollama"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/openai"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/vllm"
	"github.com/denn-gubsky/loomcycle/internal/steer"
)

// TestStreamRecovery_EveryDriversBrokenStream breaks each driver's recorded
// response every way the conformance suite can, and lets the next call answer
// whole: both loops finish the run, and what the broken call streamed is not
// part of the answer. A case the driver has a known gap for reports the broken
// answer as a finished one, so there is nothing for the loop to recover.
func TestStreamRecovery_EveryDriversBrokenStream(t *testing.T) {
	loops := []struct {
		name  string
		whole conformance.Case
		set   func(*RunOptions)
	}{
		{"append", conformance.Text, func(o *RunOptions) { o.Segments = steerSegs() }},
		{"stateful", conformance.ForcedTool, func(o *RunOptions) {
			o.Dispatcher = dispatcherFor(nil)
			o.Segments = statefulTaskSegs()
			o.Context = statefulCtx(nil)
		}},
	}
	for _, e := range conformance.Entries() {
		for _, c := range conformance.Failures() {
			if _, gap := e.Gaps[c]; gap || !e.Applies(c) {
				continue
			}
			for _, l := range loops {
				t.Run(e.Driver+"/"+string(c)+"/"+l.name, func(t *testing.T) {
					t.Parallel()
					p, stop, err := e.Start(c, l.whole)
					if err != nil {
						t.Fatal(err)
					}
					defer stop()
					// More than one retry: in the idle case the driver's short
					// timeout also holds for the good answer, on a slow machine.
					opts := RunOptions{Provider: p, Model: e.Model, MaxSameProviderRetries: 3, MaxIterations: 1}
					l.set(&opts)
					res, err, events := runRecording(t, context.Background(), opts)
					if err != nil {
						t.Fatalf("run: %v, want the second call to finish it", err)
					}
					if res.FinalText == "" {
						t.Error("no final text")
					}
					if countEvents(events, providers.EventRetry) == 0 {
						t.Error("no retry event")
					}
					if l.name == "stateful" {
						return // its prose is never streamed
					}
					var shown attempts.Text
					for _, ev := range events {
						shown.Observe(ev)
					}
					if shown.String() != res.FinalText {
						t.Errorf("a client that clears voided text shows %q, want %q", shown.String(), res.FinalText)
					}
				})
			}
		}
	}
}

// TestStreamRecovery_OnlyAPartialStreamIsVoided: a refused call streamed
// nothing, so its retry and its fallback have nothing to clear.
func TestStreamRecovery_OnlyAPartialStreamIsVoided(t *testing.T) {
	overloaded := providers.NewStreamProviderError("first", 529, "overloaded_error: Overloaded")
	for name, tc := range map[string]struct {
		provider *tieredProvider
		want     bool
	}{
		"refused":       {&tieredProvider{id: "first", errors: []error{overloaded, overloaded}}, false},
		"error first":   {&tieredProvider{id: "first", responses: [][]providers.Event{{overloaded.Event()}, {overloaded.Event()}}}, false},
		"broken midway": {&tieredProvider{id: "first", responses: [][]providers.Event{brokenStream(overloaded), brokenStream(overloaded)}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				second := &tieredProvider{id: "second", responses: [][]providers.Event{successResponse()}}
				_, err, events := runRecording(t, context.Background(), RunOptions{
					Provider: tc.provider, Model: "m", MaxSameProviderRetries: 1,
					FallbackPolicy: FallbackPolicy{Enabled: true, MaxAttempts: 1},
					ReResolve: func(context.Context, string, string, error) (providers.Provider, string, string, error) {
						return second, "m2", "", nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				seen := 0
				for _, ev := range events {
					if ev.Type != providers.EventRetry && ev.Type != providers.EventProviderFallback {
						continue
					}
					seen++
					if ev.DiscardsAttempt() != tc.want {
						t.Errorf("%s discards_attempt = %v, want %v", ev.Type, ev.DiscardsAttempt(), tc.want)
					}
				}
				if seen != 2 {
					t.Errorf("saw %d retry and fallback events, want one of each", seen)
				}
			})
		})
	}
}

// TestStreamRecovery_ATurnCancelledWhileARetryWaitsParks: the operator's stop
// during the backoff ends the turn, not the run, and no further call is made.
func TestStreamRecovery_ATurnCancelledWhileARetryWaitsParks(t *testing.T) {
	prov := &tieredProvider{id: "first", responses: [][]providers.Event{
		brokenStream(providers.NewStreamTruncated("first", "cut")), successResponse(),
	}}
	armCh := make(chan context.CancelCauseFunc, 4)
	sink := newEventSink()
	opts := turnCancelOpts(prov, nil, make(chan steer.Message, 1), armCh, sink)
	opts.MaxSameProviderRetries = 1
	emit := opts.OnEvent
	var cancelTurn context.CancelCauseFunc
	opts.OnEvent = func(ev providers.Event) {
		emit(ev)
		if ev.Type == providers.EventRetry { // on the loop's goroutine, before it waits
			cancelTurn = <-armCh
			cancelTurn(ErrTurnCancelled)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() { defer close(finished); _, _ = Run(ctx, opts) }()
	sink.waitFor(t, providers.EventAwaitingInput, 5*time.Second)
	cancel()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not end after a whole-run cancel")
	}
	if prov.calls != 1 {
		t.Errorf("calls = %d, want no call after the cancel", prov.calls)
	}
}
