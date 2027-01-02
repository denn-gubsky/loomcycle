package loop

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
)

// Every way a hold ends writes its verdict, with the round ruled on and the
// person the message came from.
func TestRun_Review_EachEndOfAHoldWritesItsVerdict(t *testing.T) {
	by := func(m steer.Message) *steer.Message { m.SentBy, m.SentByTenant = "bob", "acme"; return &m }
	released := verdict(steer.KindApprove, "")
	released.Source = steer.SourceRetune
	for name, tc := range map[string]struct {
		send *steer.Message
		ttl  time.Duration
		off  bool // review is turned off on another replica, which sends nothing
		want string
	}{
		"approved":           {send: by(verdict(steer.KindApprove, "")), want: "approved 1 bob acme"},
		"rejected":           {send: by(verdict(steer.KindReject, "")), want: "rejected 1 bob acme"},
		"sent back":          {send: by(verdict(steer.KindReject, "shorter")), want: "sent_back 1 bob acme"},
		"a plain message":    {send: by(steer.Message{Text: "shorter", Source: "api"}), want: "sent_back 1 bob acme"},
		"expired":            {ttl: time.Minute, want: "expired 1  "},
		"released":           {send: by(released), want: "released 1 bob acme"},
		"released elsewhere": {off: true, want: "released 1  "},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var off atomic.Bool
				r := startReviewRun(t, ctx, func(o *RunOptions) {
					o.ReviewTTL = tc.ttl
					o.ReviewNow = func(context.Context) bool { return !off.Load() }
				})
				r.waitFor(t, providers.EventAwaitingReview)
				if tc.send != nil {
					r.q <- *tc.send
				}
				off.Store(tc.off)
				time.Sleep(2*parkHeartbeatInterval + tc.ttl) // fake time
				v := r.waitFor(t, providers.EventReviewVerdict).ReviewVerdict
				if got := fmt.Sprintf("%s %d %s %s", v.Verdict, v.Round, v.RuledBy, v.RuledByTenant); got != tc.want || v.At.IsZero() {
					t.Errorf("verdict = %q at %v, want %q", got, v.At, tc.want)
				}
				cancel()
				r.finish(t)
			})
		})
	}
}

// A hold that was cancelled, and a verdict that was not acted on, leave none.
func TestRun_Review_OnlyAnActedOnVerdictIsWritten(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := startReviewRun(t, ctx, nil)
	r.waitFor(t, providers.EventAwaitingReview)
	stale := verdict(steer.KindApprove, "")
	stale.Round = 7
	r.q <- stale
	r.q <- verdict(steer.KindReject, "again")
	if v := r.waitFor(t, providers.EventReviewVerdict).ReviewVerdict; v.Verdict != providers.VerdictSentBack || v.Round != 1 {
		t.Errorf("first verdict = %+v, want the sent_back: the approval was for another round", v)
	}
	r.waitFor(t, providers.EventAwaitingReview)
	cancel()
	r.finish(t)
	for {
		select {
		case ev := <-r.events:
			if ev.Type == providers.EventReviewVerdict {
				t.Errorf("a cancelled hold left the verdict %+v", ev.ReviewVerdict)
			}
			continue
		default:
		}
		return
	}
}

// Review turned off while the server was down releases the resumed hold.
func TestRun_ResumeHeld_DisarmedWritesReleased(t *testing.T) {
	r := startResumedHold(t, context.Background(), func(o *RunOptions) {
		o.ReviewNow = func(context.Context) bool { return false }
	})
	if v := r.waitFor(t, providers.EventReviewVerdict).ReviewVerdict; v.Verdict != providers.VerdictReleased || v.Round == 0 {
		t.Errorf("verdict = %+v, want released at the held round", v)
	}
	r.finish(t)
}
