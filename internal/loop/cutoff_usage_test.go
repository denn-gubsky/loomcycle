package loop

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A model call that ends before its done event reports no usage. These tests
// pin that such a call is still counted, by estimate, through
// RunOptions.ChargeEstimate: once per cut-off call, never for a call that
// finished (its done event reports, as every real driver's does).

// charges records every estimate the run charged.
type charges struct {
	mu sync.Mutex
	n  []int64
}

func (c *charges) add(tokens int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n = append(c.n, tokens)
}

func (c *charges) got() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int64(nil), c.n...)
}

// streamThenHold is a provider whose first call streams one text delta (after
// reporting partial usage, when partial is set) and then holds the stream
// open until the call's ctx ends. Later calls answer and report on done.
type streamThenHold struct {
	mu      sync.Mutex
	calls   int
	partial *providers.Usage
	sent    chan struct{}
}

func (p *streamThenHold) ID() string                                   { return "scripted" }
func (p *streamThenHold) Probe(context.Context) error                  { return nil }
func (p *streamThenHold) ListModels(context.Context) ([]string, error) { return nil, nil }
func (p *streamThenHold) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}

func (p *streamThenHold) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	call := p.calls
	p.calls++
	p.mu.Unlock()
	ch := make(chan providers.Event)
	go func() {
		defer close(ch)
		if call > 0 {
			ch <- providers.Event{Type: providers.EventText, Text: "resumed"}
			ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 7, OutputTokens: 1}}
			return
		}
		if p.partial != nil && req.OnPartialUsage != nil {
			req.OnPartialUsage(*p.partial)
		}
		ch <- providers.Event{Type: providers.EventText, Text: strings.Repeat("partial answer ", 10)}
		close(p.sent)
		<-ctx.Done()
	}()
	return ch, nil
}

// TestRun_ACancelledCallIsChargedAnEstimate is the review's probe (H-2): the
// run is cancelled on the first streamed text, so the call never reaches done.
func TestRun_ACancelledCallIsChargedAnEstimate(t *testing.T) {
	prov := &streamThenHold{sent: make(chan struct{})}
	var c charges
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-prov.sent; cancel() }()
	res, _, _ := runRecording(t, ctx, RunOptions{Provider: prov, Model: "m", ChargeEstimate: c.add})
	if res.StopReason != "cancelled" {
		t.Fatalf("stop reason = %q, want cancelled", res.StopReason)
	}
	got := c.got()
	if len(got) != 1 || got[0] <= 0 {
		t.Fatalf("charges = %v, want one non-zero estimate for the cut-off call", got)
	}
}

// TestRun_ACutOffCallChargesTheDriversPartialInputCount: a driver that reported
// the prompt's size mid-stream (Anthropic's message_start) is charged that
// measured count, not a guess from the request's bytes.
func TestRun_ACutOffCallChargesTheDriversPartialInputCount(t *testing.T) {
	prov := &streamThenHold{sent: make(chan struct{}), partial: &providers.Usage{InputTokens: 5000, CacheReadTokens: 1000}}
	var c charges
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-prov.sent; cancel() }()
	runRecording(t, ctx, RunOptions{Provider: prov, Model: "m", ChargeEstimate: c.add})
	got := c.got()
	// 6000 measured input, plus the 150 bytes streamed back (50 tokens).
	if len(got) != 1 || got[0] != 6050 {
		t.Fatalf("charges = %v, want [6050]: the partial input count plus the output estimate", got)
	}
}

// TestRun_ATurnCancelledCallIsChargedAnEstimate: an operator's turn cancel
// stops the call mid-generation and parks the run; the cut-off call is
// charged, and the next turn, which finishes, is not.
func TestRun_ATurnCancelledCallIsChargedAnEstimate(t *testing.T) {
	q := make(chan steer.Message, 4)
	armCh := make(chan context.CancelCauseFunc, 8)
	sink := newEventSink()
	prov := &streamThenHold{sent: make(chan struct{})}
	var c charges
	opts := turnCancelOpts(prov, []tools.Tool{noopTool{}}, q, armCh, sink)
	opts.ChargeEstimate = c.add
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { _, _ = Run(ctx, opts); close(done) }()

	tc0 := <-armCh
	<-prov.sent
	tc0(ErrTurnCancelled)
	sink.waitFor(t, providers.EventAwaitingInput, 2*time.Second)
	q <- steer.Message{Text: "continue"}
	sink.waitFor(t, providers.EventAwaitingInput, 2*time.Second)
	cancel()
	<-done

	got := c.got()
	if len(got) != 1 || got[0] <= 0 {
		t.Fatalf("charges = %v, want one estimate for the turn-cancelled call and none for the finished one", got)
	}
}

// midStreamFailure streams some text and then fails with a retryable error.
func midStreamFailure() []providers.Event {
	return []providers.Event{
		{Type: providers.EventText, Text: "starting..."},
		providers.NewStreamProviderError("anthropic", 503, "anthropic 503: stream interrupted").Event(),
	}
}

// TestRun_EachCallCutOffByAMidStreamErrorIsCharged: two calls fail mid-stream
// and are retried on the same provider; the third finishes. Each failed call
// sent the prompt and is charged; the finished one reports on done.
func TestRun_EachCallCutOffByAMidStreamErrorIsCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prov := &tieredProvider{id: "anthropic", responses: [][]providers.Event{midStreamFailure(), midStreamFailure(), successResponse()}}
		var c charges
		res, err, events := runRecording(t, context.Background(), RunOptions{
			Provider: prov, Model: "m", MaxSameProviderRetries: 2, ChargeEstimate: c.add,
		})
		if err != nil || res.StopReason != "end_turn" {
			t.Fatalf("run: %v (stop %q), want it to recover on the third call", err, res.StopReason)
		}
		got := c.got()
		if len(got) != 2 || got[0] <= 0 || got[1] <= 0 {
			t.Fatalf("charges = %v, want two estimates, one per failed call", got)
		}
		if n := countEvents(events, providers.EventUsage); n != 1 {
			t.Errorf("usage events = %d, want 1: an estimate is not a usage event", n)
		}
	})
}

// TestRun_ACallCutOffBeforeAFallbackIsCharged: the first provider fails
// mid-stream and the run falls over to another, which finishes.
func TestRun_ACallCutOffBeforeAFallbackIsCharged(t *testing.T) {
	failing := &tieredProvider{id: "anthropic", responses: [][]providers.Event{midStreamFailure()}}
	healthy := &tieredProvider{id: "deepseek", responses: [][]providers.Event{successResponse()}}
	var c charges
	res, err, _ := runRecording(t, context.Background(), RunOptions{
		Provider:       failing,
		Model:          "claude-sonnet-4-6",
		FallbackPolicy: FallbackPolicy{Enabled: true, MaxAttempts: 3, UserTierName: "high"},
		ReResolve: func(context.Context, string, string, error) (providers.Provider, string, string, error) {
			return healthy, "deepseek-v4-pro", "", nil
		},
		ChargeEstimate: c.add,
	})
	if err != nil || res.StopReason != "end_turn" {
		t.Fatalf("run: %v (stop %q), want the fallback to finish it", err, res.StopReason)
	}
	if got := c.got(); len(got) != 1 || got[0] <= 0 {
		t.Fatalf("charges = %v, want one estimate for the call cut off before the fallback", got)
	}
}

// TestRun_ACallThatFailsTheRunMidStreamIsCharged: a permanent mid-stream error
// ends the run; the call it cut off is charged.
func TestRun_ACallThatFailsTheRunMidStreamIsCharged(t *testing.T) {
	prov := &tieredProvider{id: "anthropic", responses: [][]providers.Event{{
		{Type: providers.EventText, Text: "starting..."},
		providers.NewStreamProviderError("anthropic", 400, "anthropic 400: invalid_request_error").Event(),
	}}}
	var c charges
	_, err, _ := runRecording(t, context.Background(), RunOptions{Provider: prov, Model: "m", ChargeEstimate: c.add})
	if err == nil {
		t.Fatal("run succeeded, want the permanent error to fail it")
	}
	if got := c.got(); len(got) != 1 || got[0] <= 0 {
		t.Fatalf("charges = %v, want one estimate for the failed call", got)
	}
}

// TestRun_AFinishedCallIsNotCharged: a call that reaches done carries the
// provider's report; nothing is estimated.
func TestRun_AFinishedCallIsNotCharged(t *testing.T) {
	prov := &tieredProvider{id: "anthropic", responses: [][]providers.Event{successResponse()}}
	var c charges
	if _, err, _ := runRecording(t, context.Background(), RunOptions{Provider: prov, Model: "m", ChargeEstimate: c.add}); err != nil {
		t.Fatal(err)
	}
	if got := c.got(); len(got) != 0 {
		t.Fatalf("charges = %v, want none for a call that reported its usage", got)
	}
}

// TestRun_Stateful_AStepCutOffMidStreamIsCharged: a stateful run's model call
// goes through its own reader; a step a mid-stream error ends is charged too.
func TestRun_Stateful_AStepCutOffMidStreamIsCharged(t *testing.T) {
	prov := &tieredProvider{id: "anthropic", responses: [][]providers.Event{{
		{Type: providers.EventText, Text: "starting..."},
		providers.NewStreamProviderError("anthropic", 400, "anthropic 400: invalid_request_error").Event(),
	}}}
	var c charges
	_, err, _ := runRecording(t, context.Background(), RunOptions{
		Provider: prov, Model: "x", Dispatcher: tools.NewDispatcher(nil),
		Segments: statefulTaskSegs(), Context: statefulCtx(nil), ChargeEstimate: c.add,
	})
	if err == nil {
		t.Fatal("run succeeded, want the permanent error to fail it")
	}
	if got := c.got(); len(got) != 1 || got[0] <= 0 {
		t.Fatalf("charges = %v, want one estimate for the failed step", got)
	}
}
