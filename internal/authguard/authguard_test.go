package authguard_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authguard/authguardtest"
)

const src = "203.0.113.7"

func try(surface authguard.Surface, credential string) *authguard.Attempt {
	return &authguard.Attempt{Surface: surface, Source: src, Credential: credential}
}

// fail records n failures without holding them (Before was not asked).
func fail(g *authguard.Guard, surface authguard.Surface, credential string, n int) {
	for range n {
		g.After(context.Background(), try(surface, credential), false)
	}
}

func minted(t *testing.T) string {
	t.Helper()
	tok, _, err := auth.MintToken()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestGuard_TheAPISurfacesShareOneCountAndTheWorkerHasItsOwn(t *testing.T) {
	ctx := context.Background()
	api := []authguard.Surface{authguard.SurfaceHTTP, authguard.SurfaceGRPC, authguard.SurfaceA2A, authguard.SurfaceUIToken}
	g, _ := authguardtest.New()
	for i := range authguard.FailureLimit {
		if g.Before(ctx, try(authguard.SurfaceHTTP, "guess")) != authguard.Check {
			t.Fatalf("paused after %d failures", i)
		}
		fail(g, api[i%len(api)], "guess", 1)
	}
	for _, s := range api {
		if g.Before(ctx, try(s, "guess")) != authguard.Refuse {
			t.Errorf("%s is not paused", s)
		}
	}
	if g.Before(ctx, try(authguard.SurfaceWorker, "guess")) != authguard.Check {
		t.Error("the API's failures paused the worker endpoint")
	}
	g, _ = authguardtest.New()
	fail(g, authguard.SurfaceWorker, "guess", authguard.FailureLimit)
	if g.Before(ctx, try(authguard.SurfaceWorker, "guess")) != authguard.Refuse {
		t.Error("the worker endpoint is never paused")
	}
	if g.Before(ctx, try(authguard.SurfaceHTTP, "guess")) != authguard.Check {
		t.Error("a worker's failures paused the API")
	}
}

func TestGuard_AMintedTokenIsAlwaysChecked(t *testing.T) {
	ctx := context.Background()
	g, store := authguardtest.New()
	fail(g, authguard.SurfaceHTTP, "guess", authguard.FailureLimit)
	for _, s := range []authguard.Surface{authguard.SurfaceHTTP, authguard.SurfaceGRPC, authguard.SurfaceA2A, authguard.SurfaceUIToken, authguard.SurfaceWorker} {
		if g.Before(ctx, try(s, minted(t))) != authguard.Check {
			t.Errorf("%s: a minted token was refused unchecked", s)
		}
	}
	// A secret someone set by hand may start with the prefix.
	if g.Before(ctx, try(authguard.SurfaceHTTP, auth.TokenPrefix+"short")) != authguard.Refuse {
		t.Error("a hand-set secret with the prefix was let past the pause")
	}
	fail(g, authguard.SurfaceHTTP, minted(t), 5)
	if n := store.Failures(src); n != authguard.FailureLimit {
		t.Errorf("%d failures: minted tokens from a paused address were written to the store", n)
	}
}

func TestGuard_AWrongMintedTokenCountsOnTheAPIAndNotOnTheWorkerEndpoint(t *testing.T) {
	g, store := authguardtest.New()
	fail(g, authguard.SurfaceWorker, minted(t), 1)
	if n := store.Failures(src); n != 0 {
		t.Errorf("the worker endpoint counted %d", n)
	}
	fail(g, authguard.SurfaceHTTP, minted(t), 1)
	if n := store.Failures(src); n != 1 {
		t.Errorf("the API counted %d, want 1", n)
	}
}

func TestGuard_NothingIsCountedWithoutAFailureOrAnAddress(t *testing.T) {
	ctx := context.Background()
	g, store := authguardtest.New()
	g.After(ctx, try(authguard.SurfaceHTTP, "right"), true)
	g.After(ctx, &authguard.Attempt{Surface: authguard.SurfaceHTTP, Credential: "guess"}, false)
	if n := store.Failures(src) + store.Failures(""); n != 0 {
		t.Errorf("counted %d", n)
	}
	var none *authguard.Guard
	if none.Before(ctx, try(authguard.SurfaceHTTP, "guess")) != authguard.Check {
		t.Error("a nil guard refused")
	}
	none.After(ctx, try(authguard.SurfaceHTTP, "guess"), false)
}

// A client that hangs up has still had its guess checked.
func TestGuard_AFailureIsRecordedAfterTheClientHangsUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	st := &ctxStore{}
	g := authguard.New(st, func(count, source string) string { return count + source })
	g.After(ctx, try(authguard.SurfaceHTTP, "guess"), false)
	if st.err != nil || !st.called {
		t.Errorf("called %v under a context with err %v", st.called, st.err)
	}
}

type ctxStore struct {
	called bool
	err    error
}

func (s *ctxStore) AuthThrottleGet(context.Context, string, time.Time) (int, time.Time, error) {
	return 0, time.Time{}, nil
}

func (s *ctxStore) AuthThrottleRecordFailure(ctx context.Context, _ string, _ time.Time, _ time.Duration, _ func(int) time.Duration) (int, time.Time, error) {
	s.called, s.err = true, ctx.Err()
	return 0, time.Time{}, errors.New("store down")
}

func TestGuard_EveryRefusalTakesTheMinimumTime(t *testing.T) {
	ctx := context.Background()
	g, _ := authguardtest.New()
	timed := func(f func()) time.Duration {
		began := time.Now()
		f()
		return time.Since(began)
	}
	if d := timed(func() {
		a := try(authguard.SurfaceHTTP, "guess")
		g.Before(ctx, a)
		g.After(ctx, a, false)
	}); d < authguard.MinRefusal {
		t.Errorf("a wrong credential was refused after %v", d)
	}
	fail(g, authguard.SurfaceHTTP, "guess", authguard.FailureLimit)
	if d := timed(func() { g.Before(ctx, try(authguard.SurfaceHTTP, "guess")) }); d < authguard.MinRefusal {
		t.Errorf("a paused address was refused after %v", d)
	}
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") != "" {
		return
	}
	if d := timed(func() {
		a := try(authguard.SurfaceHTTP, minted(t))
		g.Before(ctx, a)
		g.After(ctx, a, true)
	}); d >= authguard.MinRefusal {
		t.Errorf("an accepted credential was held for %v", d)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if d := timed(func() { g.Before(gone, try(authguard.SurfaceHTTP, "guess")) }); d >= authguard.MinRefusal {
		t.Errorf("a refusal waited %v for a client that is gone", d)
	}
}

// Past the bound a refusal is answered at once: 3,000 together take the time of
// one wait, never of several in turn, and all of them end.
func TestGuard_ABoundedNumberOfRefusalsWait(t *testing.T) {
	g, _ := authguardtest.New()
	fail(g, authguard.SurfaceHTTP, "guess", authguard.FailureLimit)
	const sent, places = 3000, 1024
	var mu sync.Mutex
	waited := 0
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range sent {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			began := time.Now()
			g.Before(context.Background(), try(authguard.SurfaceHTTP, "guess"))
			if time.Since(began) >= authguard.MinRefusal {
				mu.Lock()
				waited++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	if waited == 0 {
		t.Error("no refusal waited")
	}
	// On a slow machine a place can be used twice.
	if waited > places && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
		t.Errorf("%d refusals waited at once, want at most %d", waited, places)
	}
}
