package loop

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// waitingProvider is a model-driven provider (no run budget, no lifetime limit
// of its own) whose call never answers until its ctx ends. hadClock records
// whether the run it served was given a clock.
type waitingProvider struct {
	hadClock atomic.Bool
	wall     atomic.Int64 // the clock's lifetime limit, ns
}

func (p *waitingProvider) ID() string                    { return "fake" }
func (p *waitingProvider) Probe(_ context.Context) error { return nil }
func (p *waitingProvider) ListModels(_ context.Context) ([]string, error) {
	return []string{"fake-model"}, nil
}
func (p *waitingProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (p *waitingProvider) Call(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	if clk := providers.RunClockFromContext(ctx); clk != nil {
		p.hadClock.Store(true)
		p.wall.Store(int64(clk.WallLimit()))
	}
	ch := make(chan providers.Event)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

func wallOpts(p providers.Provider, seconds int) RunOptions {
	return RunOptions{Provider: p, Model: "fake", MaxWallSeconds: seconds,
		Segments: []PromptSegment{{Role: "user", Content: []PromptContentBlock{{Type: "trusted-text", Text: "go"}}}}}
}

// A model-driven run with max_wall_seconds is ended by it: the loop calls
// OnWallLimit once the run has lived that long, and the cancel it makes ends
// the run.
func TestRun_MaxWallSecondsCallsOnWallLimitForAModelDrivenRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &waitingProvider{}
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		var fired atomic.Int32
		opts := wallOpts(p, 1)
		opts.OnWallLimit = func() {
			fired.Add(1)
			cancel(errors.New("cancelled by the server"))
		}
		start := time.Now()
		_, err := Run(ctx, opts)
		lived := time.Since(start)

		if fired.Load() != 1 {
			t.Fatalf("OnWallLimit fired %d times, want 1", fired.Load())
		}
		if lived != time.Second {
			t.Errorf("the run lived %s, want 1s", lived)
		}
		// The server's cancel ended it, not the loop's own: no wall-limit failure.
		if errors.Is(err, errWallLimit) {
			t.Errorf("err = %v; a run its OnWallLimit cancelled must not also fail as a wall limit", err)
		}
		if !p.hadClock.Load() || time.Duration(p.wall.Load()) != time.Second {
			t.Errorf("the run's clock: present=%v limit=%s, want a 1s limit on it", p.hadClock.Load(), time.Duration(p.wall.Load()))
		}
	})
}

// A run with no limit of its own gets no clock, as before: it must neither
// inherit nor pause a parent's.
func TestRun_NoMaxWallSecondsGivesAModelDrivenRunNoClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &waitingProvider{}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		parent := providers.WithRunClock(ctx, providers.NewRunClock(time.Now(), providers.RunClockState{}))
		_, _ = Run(parent, wallOpts(p, 0))
		if p.hadClock.Load() {
			t.Error("a run with no max_wall_seconds saw a clock — its parent's leaked to it")
		}
	})
}

// codeAgentWaitingProvider is waitingProvider with a code-js provider's shape:
// unbounded iterations and a lifetime limit of its own.
type codeAgentWaitingProvider struct {
	waitingProvider
	wall time.Duration
}

func (p *codeAgentWaitingProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true, UnboundedIterations: true, RunWallLimit: p.wall}
}

// When nothing else ends a run at its limit, the loop does, and the run says
// why: stop reason wall_limit, as a run the registry's wall-limit cancel ended
// reports. It used to report "cancelled" — the mid-turn cancel exit's — on a
// run that is recorded failed.
func TestRun_TheLoopEndsARunAtItsWallLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prov    providers.Provider
		seconds int
		tweak   func(*RunOptions)
		lives   time.Duration
		want    string // in the error
	}{
		{"no canceller", &waitingProvider{}, 1, nil, time.Second, "(max_wall_seconds)"},
		{"the cancel it asked for never lands", &waitingProvider{}, 1, func(o *RunOptions) {
			o.wallCancelGrace = 200 * time.Millisecond
			o.OnWallLimit = func() {} // a registry that no longer knows the run
		}, 1200 * time.Millisecond, "(max_wall_seconds)"},
		{"a resumed run keeps the lifetime it had already used", &waitingProvider{}, 60, func(o *RunOptions) {
			o.RunClockCarry = providers.RunClockState{Wall: 2 * time.Minute}
		}, 0, "(max_wall_seconds)"},
		{"a code agent's provider limit", &codeAgentWaitingProvider{wall: 300 * time.Millisecond}, 0, nil,
			300 * time.Millisecond, "(providers.code-js.options.max_wall_seconds)"},
		{"the tighter of the two limits", &codeAgentWaitingProvider{wall: 5 * time.Second}, 1, nil, time.Second, "(max_wall_seconds)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opts := wallOpts(tc.prov, tc.seconds)
				if tc.tweak != nil {
					tc.tweak(&opts)
				}
				start := time.Now()
				res, err := Run(context.Background(), opts)
				if !errors.Is(err, errWallLimit) || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want a wall-limit failure naming %s", err, tc.want)
				}
				if res.StopReason != StopReasonWallLimit {
					t.Errorf("stop_reason = %q, want %q", res.StopReason, StopReasonWallLimit)
				}
				if lived := time.Since(start); lived != tc.lives {
					t.Errorf("the run lived %s, want %s", lived, tc.lives)
				}
			})
		})
	}
}

// A watcher that panics fails the run instead of crashing the process or
// leaving the run with no limit: the run here waits on a call that only its
// ctx ends, so a watcher that died quietly would leave it running forever.
func TestRun_WallLimitWatcherPanicFailsTheRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		opts := wallOpts(&waitingProvider{}, 1)
		opts.OnWallLimit = func() { panic("on-limit callback bug") }
		if _, err := Run(context.Background(), opts); !errors.Is(err, errWallWatcherPanicked) {
			t.Errorf("err = %v, want the run failed because its lifetime watcher panicked", err)
		}
	})
}
