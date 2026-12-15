package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// openMemberStreams opens n streams of the shared surface as p and reports
// how many the route kept open; the rest it refused. The streams stay open
// until ctx ends; wg waits for them.
func openMemberStreams(t *testing.T, ctx context.Context, f *sharedFixture, p *auth.Principal, n int, wg *sync.WaitGroup) int {
	t.Helper()
	open := 0
	for range n {
		r := httptest.NewRequest(http.MethodGet, sharedBase+fluidStreamPath, nil).WithContext(auth.WithPrincipal(ctx, *p))
		r.Host = "board.example"
		r.Header.Set("Authorization", "Bearer lc_test")
		w := &syncRecorder{ResponseRecorder: httptest.NewRecorder()}
		done := make(chan struct{})
		wg.Add(1)
		go func() { defer wg.Done(); defer close(done); f.mux.ServeHTTP(w, r) }()
		deadline := time.After(10 * time.Second)
	wait:
		for {
			select {
			case <-done:
				break wait // refused: the route answered and returned
			case <-deadline:
				t.Fatalf("stream %d of %s neither opened nor was refused", open, p.Subject)
			default:
				if strings.Contains(w.body(), `"rev":3`) {
					open++
					break wait
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
	}
	return open
}

// One member's open streams cannot take every one of the workspace's
// slots (M1 of the review of #3561): a member holds at most their own
// bound, the members together leave the owner's reserve, and the owner's
// page still opens.
func TestExposureGate_MemberStreamsCannotStarveTheOwner(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	f.lim.MaxConnections = 8
	f.rebuild()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()

	if n := openMemberStreams(t, ctx, f, bob, 8, &wg); n != defaultMemberConnections {
		t.Errorf("bob kept %d streams open; want his own bound %d", n, defaultMemberConnections)
	}
	// carol is a member too: the members together leave the owner's
	// reserve, here half the workspace's slots.
	openMemberStreams(t, ctx, f, carol, 8, &wg)
	if w := f.as(alice, http.MethodGet, sharedBase+fluidTreePath, nil); w.Code != http.StatusOK {
		t.Fatalf("the owner's page with the members' streams open: %d %s; want 200", w.Code, w.Body)
	}
}

// One member's flood of requests is refused by their own bucket before it
// spends the workspace's: the owner's next request is still served.
func TestExposureGate_MemberRequestFloodLeavesTheOwnerServed(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	f.lim.RequestsPerSecond = 4
	f.rebuild()
	codes := map[int]int{}
	for range 20 {
		codes[f.as(bob, http.MethodGet, sharedBase+fluidTreePath, nil).Code]++
	}
	if codes[http.StatusTooManyRequests] == 0 {
		t.Fatalf("bob's 20 quick requests at 4/s gave %v; want some 429", codes)
	}
	if w := f.as(alice, http.MethodGet, sharedBase+fluidTreePath, nil); w.Code != http.StatusOK {
		t.Fatalf("the owner after bob's flood: %d %s; want 200", w.Code, w.Body)
	}
}

// At workspace.expose.max_connections 1 the one slot is the owner's: a
// member is refused, and the owner is admitted (the re-review of M1).
func TestExposureGate_OwnerKeepsTheOnlySlot(t *testing.T) {
	g := newExposureGate(exposeRouteLimits{MaxConnections: 1})
	if release, why := g.admit("ws_1", "bob"); why == "" {
		release()
		t.Fatal("a member took the workspace's only slot")
	}
	release, why := g.admit("ws_1", "")
	if why != "" {
		t.Fatalf("the owner at max_connections 1: %q", why)
	}
	release()
}

// Members never leave the owner less than one whole request token, even
// at requests_per_second 1, where a quarter of the burst is half a token
// (the re-review of M1).
func TestExposureGate_MembersLeaveTheOwnerAWholeToken(t *testing.T) {
	g := newExposureGate(exposeRouteLimits{MaxConnections: 32, RequestsPerSecond: 1})
	now := time.Now()
	c := g.counters("ws_1", now)
	// One and a half tokens left; the admits below come microseconds later,
	// so the refill adds next to nothing.
	c.requests.tokens, c.requests.at = 1.5, time.Now()
	if release, why := g.admit("ws_1", "carol"); why == "" {
		release()
		t.Fatal("a member took a token that left the owner half of one")
	}
	release, why := g.admit("ws_1", "")
	if why != "" {
		t.Fatalf("the owner after the member was refused: %q", why)
	}
	release()
}
