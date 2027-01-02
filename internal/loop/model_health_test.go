package loop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// healthReports records what a run tells the resolver about its model, in
// order, as "stalled provider/model" and so on.
type healthReports []string

func (h *healthReports) hook(o *RunOptions) {
	o.MarkStalled = func(p, m, _ string) { *h = append(*h, "stalled "+p+"/"+m) }
	o.ClearStall = func(p, m string) { *h = append(*h, "cleared "+p+"/"+m) }
	// The loop computes no cooldown of its own: 0 is the resolver's default.
	o.MarkRateLimited = func(p, m string, after time.Duration) {
		*h = append(*h, fmt.Sprintf("rate limited %s/%s after %s", p, m, after))
	}
	o.ReportOperatorKeyRefusal = func(p, _ string) { *h = append(*h, "operator key refused by "+p) }
}

// What one failed call says about the model it was made to. Only a fault of
// the model itself may stall it: a stall takes the model from every other run
// until the next probe. A rate limit cools it for a moment instead — stalling
// on a 429 once cascaded every following admission into a 503 — and a
// rejected request says nothing about it: a 400 from one agent's sampling
// setting once left a whole tier answering 503.
func TestRun_ModelHealthReportsOfAFailedCall(t *testing.T) {
	keyed := func(source, msg string) error { return providers.WithKeySource(errors.New(msg), source) }
	for _, tc := range []struct {
		name   string
		err    error                  // of the call, or
		stream *providers.StreamError // carried by the stream it opened
		want   []string
	}{
		{"500 stalls, and does not clear the stall it set", errors.New("anthropic 500: upstream timeout"), nil, []string{"stalled p/m"}},
		{"404 stalls: no run can use a missing model", errors.New("anthropic 404: model: m not found"), nil, []string{"stalled p/m"}},
		{"429 cools", errors.New("anthropic 429: rate limit exceeded"), nil, []string{"rate limited p/m after 0s"}},
		{"429 in the stream cools", nil, providers.NewStreamProviderError("anthropic", 429, "anthropic 429: rate limit exceeded mid-stream"), []string{"rate limited p/m after 0s"}},
		{"400", errors.New("anthropic 400: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"`temperature` is deprecated for this model.\"}}"), nil, nil},
		{"400 in the stream", nil, providers.NewStreamProviderError("anthropic", 400, "anthropic 400: invalid_request_error mid-stream"), nil},
		{"401 with a key of unknown source", errors.New("anthropic 401: invalid x-api-key"), nil, nil},
		{"403", errors.New("anthropic 403: permission denied"), nil, nil},
		{"422", errors.New("openai 422: unprocessable"), nil, nil},
		// The server confirms a refusal of its own key with a probe before it
		// takes the provider out. A tenant's or a user's key, or a 403 about the
		// model rather than the key, says nothing about the operator's.
		{"the operator's key refused", keyed("operator", "anthropic 401: invalid x-api-key"), nil, []string{"operator key refused by p"}},
		{"a tenant's key refused", keyed("tenant", "anthropic 401: invalid x-api-key"), nil, nil},
		{"a user's key refused", keyed("user", "anthropic 401: invalid x-api-key"), nil, nil},
		{"the operator's key has no access to the model", keyed("operator", `anthropic 403: {"message":"AccessDeniedException: You don't have access to the model"}`), nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachLoop(t, func(t *testing.T, l recoveryLoop) {
				var got healthReports
				prov := &tieredProvider{id: "p", errors: []error{tc.err}, responses: [][]providers.Event{brokenStream(tc.stream)}}
				opts := RunOptions{Provider: prov, Model: "m", Segments: steerSegs()}
				l.set(&opts)
				got.hook(&opts)
				if _, err := Run(context.Background(), opts); err == nil {
					t.Error("the run must report the error")
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("reported %q, want %q", []string(got), tc.want)
				}
			})
		})
	}
}

// An iteration that produced a message clears the model's stall. Without it a
// stall one passing failure set lasts until the next probe, which can take a
// whole tier's cascade down in between (the 2026-05-15 incident).
func TestRun_ASuccessfulIterationClearsTheStall(t *testing.T) {
	forEachLoop(t, func(t *testing.T, l recoveryLoop) {
		var got healthReports
		opts := RunOptions{Provider: &tieredProvider{id: "p", responses: [][]providers.Event{l.good}}, Model: "m", Segments: steerSegs()}
		l.set(&opts)
		got.hook(&opts)
		if _, err := Run(context.Background(), opts); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if want := []string{"cleared p/m"}; !slices.Equal(got, want) {
			t.Errorf("reported %q, want %q", []string(got), want)
		}
	})
}

// cancellingProvider cancels the run while its call is out, then lets it fail as
// scripted.
type cancellingProvider struct {
	*tieredProvider
	cancel context.CancelFunc
}

func (p cancellingProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.cancel()
	return p.tieredProvider.Call(ctx, req)
}

// A call that fails because its run was cancelled is not the provider's fault,
// whatever the error says: a 500 here would stall the model otherwise.
func TestRun_ACancelledRunReportsNothingAboutTheModel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		stream *providers.StreamError
	}{
		{"the call fails", errors.New("anthropic 500: aborted"), nil},
		{"its stream breaks", nil, providers.NewStreamProviderError("anthropic", 500, "anthropic 500: aborted")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachLoop(t, func(t *testing.T, l recoveryLoop) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var got healthReports
				prov := &tieredProvider{id: "p", errors: []error{tc.err}, responses: [][]providers.Event{brokenStream(tc.stream)}}
				opts := RunOptions{Provider: cancellingProvider{prov, cancel}, Model: "m", Segments: steerSegs()}
				l.set(&opts)
				got.hook(&opts)
				_, _ = Run(ctx, opts)
				if prov.calls != 1 || len(got) != 0 {
					t.Errorf("%d calls, reported %q; want one call and no report", prov.calls, []string(got))
				}
			})
		})
	}
}

// A 429 never stalls the model, also when the host wired no MarkRateLimited.
func TestRun_A429WithNoRateLimitHookDoesNotStall(t *testing.T) {
	stalls := 0
	_, err := Run(context.Background(), RunOptions{
		Provider: &erroringProvider{err: errors.New("anthropic 429: rate limit exceeded")}, Model: "m", Segments: steerSegs(),
		MarkStalled: func(_, _, _ string) { stalls++ },
	})
	if err == nil || stalls != 0 {
		t.Errorf("err = %v with %d stalls, want the 429 and no stall", err, stalls)
	}
}

// A call refused for a passing reason is made again on the same provider,
// after 100ms and three times as long each time. Only when the retries are
// spent is the model cooled and the error returned.
func TestRun_SameProviderRetries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		max    int
		fails  int // calls refused before one succeeds
		err    string
		waits  []int64 // ms, one retry event each
		cooled int
	}{
		{"a retry absorbs the 429", 2, 1, "fake 429: rate_limited", []int64{100}, 0},
		{"retries spent", 2, 99, "fake 429: rate_limited", []int64{100, 300}, 1},
		{"off by default", 0, 99, "fake 429: rate_limited", nil, 1},
		{"a permanent error is not retried", 3, 99, "fake 422: bad payload", nil, 0},
		// An operator asking for 100 would otherwise hold a run for hours.
		{"never more than 5", 100, 99, "fake 429: rate_limited", []int64{100, 300, 900, 2700, 8100}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				prov := &retryableFakeProvider{responses: [][]providers.Event{endTurn("ok")}}
				for range tc.fails {
					prov.errs = append(prov.errs, errors.New(tc.err))
				}
				var waits []int64
				var total time.Duration
				cooled := 0
				start := time.Now()
				res, err := Run(context.Background(), RunOptions{
					Provider: prov, Model: "fake-model", Segments: steerSegs(),
					MaxSameProviderRetries: tc.max,
					MarkRateLimited:        func(_, _ string, _ time.Duration) { cooled++ },
					OnEvent: func(ev providers.Event) {
						if ev.Type != providers.EventRetry {
							return
						}
						waits = append(waits, ev.Retry.WaitMs)
						total += time.Duration(ev.Retry.WaitMs) * time.Millisecond
						if ev.Retry.Attempt != len(waits) || ev.Retry.Provider != "fake" {
							t.Errorf("retry event %+v, want attempt %d of fake", ev.Retry, len(waits))
						}
					},
				})
				if tc.fails > len(tc.waits) {
					if err == nil || !strings.Contains(err.Error(), tc.err) {
						t.Errorf("err = %v, want %q", err, tc.err)
					}
				} else if err != nil || res.StopReason != "end_turn" {
					t.Errorf("stop %q, err %v; want the run to recover", res.StopReason, err)
				}
				if !slices.Equal(waits, tc.waits) || len(prov.calls) != 1+len(tc.waits) {
					t.Errorf("%d calls, waiting %v ms; want %d, waiting %v", len(prov.calls), waits, 1+len(tc.waits), tc.waits)
				}
				if took := time.Since(start); took != total {
					t.Errorf("the run took %s, want the %s it said it waits", took, total)
				}
				if cooled != tc.cooled {
					t.Errorf("MarkRateLimited called %d times, want %d", cooled, tc.cooled)
				}
			})
		})
	}
}
