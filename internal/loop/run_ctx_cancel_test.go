package loop

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// cutStreamProvider streams "partial" and then holds the turn open until the
// call's ctx ends, closing the stream the way a driver does when its request
// is cancelled: with no done event, and — when errFrame is set — with the
// error frame a driver's failed read surfaces. finishFirst instead sends done
// and then ends the run itself before closing, so the turn finished first.
type cutStreamProvider struct {
	errFrame    bool
	finishFirst func()
	streamed    chan struct{} // closed once "partial" is on the channel
}

func (p *cutStreamProvider) ID() string                                   { return "stub" }
func (p *cutStreamProvider) Probe(context.Context) error                  { return nil }
func (p *cutStreamProvider) ListModels(context.Context) ([]string, error) { return []string{"m"}, nil }
func (p *cutStreamProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (p *cutStreamProvider) Call(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	ch := make(chan providers.Event, 4)
	go func() {
		defer close(ch)
		ch <- providers.Event{Type: providers.EventText, Text: "partial"}
		if p.streamed != nil {
			close(p.streamed)
		}
		if p.finishFirst != nil {
			ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
			p.finishFirst()
			<-ctx.Done()
			return
		}
		<-ctx.Done()
		if p.errFrame {
			ch <- providers.NewStreamReadError(ctx, "stub", ctx.Err()).Event()
		}
	}()
	return ch, nil
}

// A run whose ctx ends while the model is mid-turn ends cancelled, with the
// ctx's error and no done event. The stream just closing used to be read as a
// finished turn, so the run was recorded completed with its partial text; a
// stateful step with no patch retries left took the cut prose as its answer.
// A driver whose read failed on the cancelled request sends an error frame
// first, which is the cancel too and not a provider fault.
func TestRun_RunCtxEndedMidTurnEndsCancelled(t *testing.T) {
	for _, tc := range []struct {
		name     string
		errFrame bool
		want     error
	}{
		{"cancelled", false, context.Canceled},
		{"cancelled, error frame", true, context.Canceled},
		{"deadline", false, context.DeadlineExceeded},
		{"deadline, error frame", true, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachLoop(t, func(t *testing.T, l recoveryLoop) {
				synctest.Test(t, func(t *testing.T) {
					// The provider holds the turn open until the ctx ends, so
					// that is always mid-turn, after the text.
					p := &cutStreamProvider{errFrame: tc.errFrame, streamed: make(chan struct{})}
					ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
					defer cancel()
					if tc.want == context.Canceled {
						go func() { <-p.streamed; cancel() }()
					}
					opts := RunOptions{Provider: p, Model: "m"}
					l.set(&opts)
					if opts.Context != nil {
						opts.Context.MaxPatchRetries = new(int)
					}
					res, err, events := runRecording(t, ctx, opts)
					if !errors.Is(err, tc.want) || res.StopReason != "cancelled" {
						t.Fatalf("Run = (stop %q, text %q, err %v), want cancelled with %v", res.StopReason, res.FinalText, err, tc.want)
					}
					if l.name == "append" && res.FinalText != "partial" {
						t.Errorf("final text = %q, want the partial text the turn had streamed", res.FinalText)
					}
					if n := countEvents(events, providers.EventDone); n != 0 {
						t.Errorf("EventDone count = %d, want 0: a cancelled run must not report done", n)
					}
				})
			})
		})
	}
}

// A turn the model finished (done arrived) before the run's ctx ended is a
// finished run: it completes on its answer.
func TestRun_TurnDoneBeforeRunCtxCancelCompletes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &cutStreamProvider{finishFirst: cancel}
	res, err, _ := runRecording(t, ctx, RunOptions{Provider: p, Model: "m"})
	if err != nil {
		t.Fatalf("Run err = %v, want nil: the turn finished before the cancel", err)
	}
	if res.StopReason != "end_turn" || res.FinalText != "partial" {
		t.Errorf("result = (%q, %q), want (end_turn, partial)", res.StopReason, res.FinalText)
	}
}
