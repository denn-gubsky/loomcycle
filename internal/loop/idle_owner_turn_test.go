package loop

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/steer"
)

// H-N1: a channel that wakes a parked run every so often does not keep it
// alive. The idle window counts from the park that followed the operator's
// last turn, not from the start of each park, so with wakes coming faster
// than the window and no operator turn the run still ends at the window.
func TestRun_Interactive_ChannelWakesDoNotRestartTheIdleWindow(t *testing.T) {
	q := make(chan steer.Message, 16)
	const idle = 400 * time.Millisecond
	var log settleLog
	var mu sync.Mutex
	var sinces []time.Time
	r := startIdleRun(t, context.Background(), q, func(o *RunOptions) {
		o.IdleTimeout = idle
		o.CloseSteerIfEmpty = func() bool { return len(q) == 0 }
		o.OnChannel = func(steer.Message) error { return nil }
		// The link hold is asked at each passed deadline with the instant
		// the window counts from: it must be the same one every time.
		o.IdleExtend = func(_ context.Context, since time.Time) time.Time {
			mu.Lock()
			sinces = append(sinces, since)
			mu.Unlock()
			return time.Time{}
		}
	})
	r.waitPark(t, "first turn")
	firstPark := time.Now()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tk := time.NewTicker(idle / 4)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-r.done:
				return
			case <-tk.C:
				select {
				case q <- log.delivery("app/events", true, `{"tick":1}`):
				default:
				}
			}
		}
	}()
	// Without the fix the run never ends; the bound below only says how soon
	// it must. A loaded runner (LOOMCYCLE_TEST_SKIP_TIMING=1) gets a wide
	// bound and no check of the exact time.
	skipTiming := os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1"
	within := 3 * time.Second
	if skipTiming {
		within = 30 * time.Second
	}
	r.waitEnd(t, within)
	if took := time.Since(firstPark); !skipTiming && took > idle*5/2 {
		t.Errorf("the run ended %v after its first park; wakes restarted the %v window", took, idle)
	} else if skipTiming {
		t.Logf("end time not checked (%v): LOOMCYCLE_TEST_SKIP_TIMING is set", took)
	}
	if r.res.StopReason != StopReasonIdleTimeout {
		t.Errorf("stop reason = %q, want %q", r.res.StopReason, StopReasonIdleTimeout)
	}
	if n := len(r.requests()); n < 2 {
		t.Fatalf("provider calls = %d: no wake was taken, so the test proved nothing", n)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, s := range sinces {
		if !s.Equal(sinces[0]) {
			t.Errorf("the hold was asked with idleSince %v and %v: it must count from one instant", sinces[0], s)
		}
	}
}

// An operator turn starts a new window: the anchor moves to the park after it.
func TestRun_Interactive_AnOperatorTurnAfterWakesStartsAFreshWindow(t *testing.T) {
	q := make(chan steer.Message, 16)
	const idle = 400 * time.Millisecond
	var log settleLog
	r := startIdleRun(t, context.Background(), q, func(o *RunOptions) {
		o.IdleTimeout = idle
		o.CloseSteerIfEmpty = func() bool { return len(q) == 0 }
		o.OnChannel = func(steer.Message) error { return nil }
	})
	r.waitPark(t, "first turn")
	time.Sleep(idle / 2)
	q <- log.delivery("app/events", true, `{"tick":1}`)
	r.waitPark(t, "the wake's turn")
	q <- steer.Message{Text: "still here"}
	r.waitPark(t, "the operator's turn")
	parked := time.Now()
	within := 3 * time.Second
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1" {
		within = 30 * time.Second // a loaded runner: only that it ends
	}
	r.waitEnd(t, within)
	if waited := time.Since(parked); waited < idle*3/4 {
		t.Errorf("the park after the operator's turn ended after %v: it did not get a full %v window", waited, idle)
	}
}
