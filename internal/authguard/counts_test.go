package authguard_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authguard/authguardtest"
)

// Guesses that arrive together are looked up a few at a time, so a burst gets
// no more than the limit and one round of checks past it.
func TestGuard_ABurstOfGuessesIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, _ := authguardtest.New()
		var checked, inProgress, most atomic.Int32
		var wg sync.WaitGroup
		for range 500 {
			wg.Go(func() {
				a := try(authguard.SurfaceHTTP, "a-hand-set-guess")
				if g.Before(t.Context(), a) == authguard.Refuse {
					return
				}
				checked.Add(1)
				if n := inProgress.Add(1); n > most.Load() {
					most.Store(n)
				}
				time.Sleep(time.Millisecond) // the lookup
				inProgress.Add(-1)
				g.After(t.Context(), a, false)
			})
		}
		wg.Wait()
		if n := checked.Load(); n >= 2*authguard.FailureLimit {
			t.Errorf("%d of 500 guesses sent together were checked, want fewer than %d", n, 2*authguard.FailureLimit)
		}
		if n := most.Load(); n > authguard.FailureLimit {
			t.Errorf("%d guesses were checked at once", n)
		}
	})
}

// The bound delays right bearers sent together; it refuses none.
func TestGuard_ABurstOfRightBearersIsAllAdmitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, _ := authguardtest.New()
		var wg sync.WaitGroup
		for range 500 {
			wg.Go(func() {
				a := try(authguard.SurfaceHTTP, "the-right-one")
				if g.Before(t.Context(), a) == authguard.Refuse {
					t.Error("a right bearer was refused")
					return
				}
				time.Sleep(time.Millisecond)
				g.After(t.Context(), a, true)
			})
		}
		wg.Wait()
	})
}

// A caller that returns without After (a fault, a panic) gives its place back
// when its request ends.
func TestGuard_AnUnfinishedCheckGivesItsPlaceBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, _ := authguardtest.New()
		for range 3 * authguard.FailureLimit {
			ctx, cancel := context.WithCancel(t.Context())
			if g.Before(ctx, try(authguard.SurfaceHTTP, "x")) == authguard.Refuse {
				t.Fatal("refused: a finished request still holds a place")
			}
			cancel()
			synctest.Wait()
		}
	})
}

// The conversion workers share one hand-set token, so a token that looks like
// a minted one is paused there as any other is, on a count of its own.
func TestGuard_TheConversionServicePausesEveryForm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, _ := authguardtest.New()
		tok := minted(t)
		fail(g, authguard.SurfaceConversion, tok, authguard.FailureLimit)
		if g.Before(t.Context(), try(authguard.SurfaceConversion, tok)) != authguard.Refuse {
			t.Error("a paused address was checked")
		}
		if g.Before(t.Context(), try(authguard.SurfaceHTTP, "x")) != authguard.Check {
			t.Error("a conversion worker's wrong tokens paused the API")
		}
	})
}

func TestGuard_SpendAdmitsUpToTheLimit(t *testing.T) {
	g, _ := authguardtest.New()
	for i := range 3 {
		if !g.Spend(t.Context(), "k:x", time.Minute, 3) {
			t.Fatalf("request %d refused", i+1)
		}
	}
	if g.Spend(t.Context(), "k:x", time.Minute, 3) {
		t.Error("a request past the limit went ahead")
	}
	if g.Held(t.Context(), "k:y") {
		t.Error("another key is held")
	}
}

type brokenStore struct{}

func (brokenStore) AuthThrottleGet(context.Context, string, time.Time) (int, time.Time, error) {
	return 0, time.Time{}, errors.New("down")
}

func (brokenStore) AuthThrottleRecordFailure(context.Context, string, time.Time, time.Duration, func(int) time.Duration) (int, time.Time, error) {
	return 0, time.Time{}, errors.New("down")
}

// A gate whose count cannot be read or written admits nothing.
func TestGuard_AGateFailsClosed(t *testing.T) {
	g := authguard.New(brokenStore{}, func(count, source string) string { return count + source })
	if !g.Held(t.Context(), "k") {
		t.Error("an unreadable count admits a guess")
	}
	if g.Spend(t.Context(), "k", time.Minute, 3) {
		t.Error("an unreadable count admits a request")
	}
}

// slowStore takes as long as a write may.
type slowStore struct{ brokenStore }

func (slowStore) AuthThrottleRecordFailure(ctx context.Context, _ string, _ time.Time, _ time.Duration, _ func(int) time.Duration) (int, time.Time, error) {
	<-ctx.Done()
	return 0, time.Time{}, ctx.Err()
}

// A store that is slow to write neither lifts the limit nor makes the
// address's other bearers queue behind the writes.
func TestGuard_ASlowStoreHoldsNobodyUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := authguard.New(slowStore{}, func(count, source string) string { return count + source })
		var checked atomic.Int32
		var wg sync.WaitGroup
		start := time.Now()
		for range 1000 {
			wg.Go(func() {
				a := try(authguard.SurfaceHTTP, "a-hand-set-guess")
				if g.Before(t.Context(), a) == authguard.Refuse {
					if took := time.Since(start); took > time.Second {
						t.Errorf("a queued bearer was answered after %v", took)
					}
					return
				}
				checked.Add(1)
				time.Sleep(time.Millisecond)
				g.After(t.Context(), a, false)
			})
		}
		wg.Wait()
		if n := checked.Load(); n >= 2*authguard.FailureLimit {
			t.Errorf("%d guesses were checked, want fewer than %d", n, 2*authguard.FailureLimit)
		}
	})
}

// A guess that waited for a place is refused when the ones before it used up
// the limit: the hold is asked after the place is taken.
func TestChecking_AGuessThatWaitedSeesTheFailuresBeforeIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, _ := authguardtest.New()
		const limit = 5
		var wg sync.WaitGroup
		var checked atomic.Int32
		for range 200 {
			wg.Go(func() {
				release, ok := g.Checking(t.Context(), "k")
				defer release()
				if !ok {
					return
				}
				checked.Add(1)
				time.Sleep(time.Millisecond) // the lookup
				_, _ = g.Count(t.Context(), "k", time.Minute, authguard.After(limit, time.Minute))
			})
		}
		wg.Wait()
		if n := checked.Load(); n > limit+authguard.FailureLimit {
			t.Fatalf("%d of 200 guesses sent together were checked, want at most %d", n, limit+authguard.FailureLimit)
		}
	})
}
