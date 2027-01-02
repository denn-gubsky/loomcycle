package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/webui"
)

const throttleTestLegacy = "legacy-secret-for-the-throttle-test-0123456789"

// bearerReq is a request carrying bearer from the client address addr.
func bearerReq(addr, bearer string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/v1/_routing", nil)
	r.RemoteAddr = addr + ":40000"
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	return r
}

// TestAuthMiddleware_FailedBearersFromOneSourceAreThrottled pins ruling R10
// (A-7): once a source address has sent authguard.FailureLimit wrong bearers, its
// next request is refused with 429 before any compare, a right bearer
// included; another address is unaffected, and requests that present no
// bearer are not counted.
func TestAuthMiddleware_FailedBearersFromOneSourceAreThrottled(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		s, _ := tokenAuthServer(t, throttleTestLegacy)
		const attacker, owner, browser = "203.0.113.7", "198.51.100.4", "192.0.2.9"
		for i := 0; i < authguard.FailureLimit; i++ {
			if code, _ := through(s, bearerReq(attacker, "wrong-guess")); code != http.StatusUnauthorized {
				t.Fatalf("guess %d: status %d, want 401", i+1, code)
			}
		}
		code, reached := through(s, bearerReq(attacker, throttleTestLegacy))
		if code != http.StatusTooManyRequests || reached {
			t.Fatalf("a right bearer from the throttled source: status %d reached=%v, want 429 unreached", code, reached)
		}
		if code, reached := through(s, bearerReq(owner, throttleTestLegacy)); code != http.StatusOK || !reached {
			t.Fatalf("another address: status %d reached=%v, want 200", code, reached)
		}
		for i := 0; i < 2*authguard.FailureLimit; i++ {
			through(s, bearerReq(browser, ""))
		}
		if code, _ := through(s, bearerReq(browser, throttleTestLegacy)); code != http.StatusOK {
			t.Fatalf("requests with no bearer were counted: status %d", code)
		}
	})
}

// TestUILogin_FailedPastesFromOneSourceAreThrottled: the paste login is the
// same guess as a bearer and shares its count.
func TestUILogin_FailedPastesFromOneSourceAreThrottled(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		s, _, _ := sessionTestServer(t, throttleTestLegacy)
		from := func(r *http.Request) { r.RemoteAddr = "203.0.113.8:40000" }
		for i := 0; i < authguard.FailureLimit; i++ {
			if rec := doLogin(t, s, loginReq("wrong-guess", from)); rec.Code != http.StatusUnauthorized {
				t.Fatalf("paste %d: status %d, want 401", i+1, rec.Code)
			}
		}
		if rec := doLogin(t, s, loginReq(throttleTestLegacy, from)); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("a right token from the throttled source: status %d, want 429", rec.Code)
		}
	})
}

// TestAuthMiddleware_EveryBearerRouteIsThrottled: the bearer secret reaches
// authenticateRequest by three routes (the Authorization header, the
// WebSocket bearer subprotocol, the legacy bearer cookie); wrong values by
// each are counted and a throttled source is refused by each.
func TestAuthMiddleware_EveryBearerRouteIsThrottled(t *testing.T) {
	routes := map[string]func(r *http.Request, secret string){
		"authorization header": func(r *http.Request, secret string) {
			r.Header.Set("Authorization", "Bearer "+secret)
		},
		"websocket subprotocol": func(r *http.Request, secret string) {
			r.URL.Path = "/v1/client-tools"
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
			r.Header.Set("Sec-WebSocket-Protocol", "loomcycle.client-tools.v1, bearer."+secret)
		},
		"legacy bearer cookie": func(r *http.Request, secret string) {
			r.AddCookie(&http.Cookie{Name: webui.LegacyBearerCookie, Value: secret})
		},
	}
	for name, present := range routes {
		t.Run(name, func(t *testing.T) {
			onFakeClock(t, func(t *testing.T) {
				s, _ := tokenAuthServer(t, throttleTestLegacy)
				req := func(secret string) *http.Request {
					r := bearerReq("203.0.113.9", "")
					present(r, secret)
					return r
				}
				for i := 0; i < authguard.FailureLimit; i++ {
					if code, _ := through(s, req("wrong-guess")); code != http.StatusUnauthorized {
						t.Fatalf("guess %d: status %d, want 401", i+1, code)
					}
				}
				if code, reached := through(s, req(throttleTestLegacy)); code != http.StatusTooManyRequests || reached {
					t.Fatalf("a right secret from the throttled source: status %d reached=%v, want 429 unreached", code, reached)
				}
			})
		})
	}
}

// TestAuthMiddleware_ASessionCookieIsNotThrottled: the throttle paces guesses
// of the bearer secret only. A browser signed in with a session keeps working
// from a source that is throttled for bearers.
func TestAuthMiddleware_ASessionCookieIsNotThrottled(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		s, _, _ := sessionTestServer(t, throttleTestLegacy)
		from := func(r *http.Request) { r.RemoteAddr = "203.0.113.10:40000" }
		c := mustSession(t, s, throttleTestLegacy, from)
		for i := 0; i < authguard.FailureLimit; i++ {
			through(s, bearerReq("203.0.113.10", "wrong-guess"))
		}
		if code, _ := through(s, bearerReq("203.0.113.10", throttleTestLegacy)); code != http.StatusTooManyRequests {
			t.Fatalf("precondition: the source is not throttled (status %d)", code)
		}
		if code, reached := through(s, sessionReq(http.MethodGet, "/v1/_routing", c, from)); code != http.StatusOK || !reached {
			t.Fatalf("the signed-in session from the throttled source: status %d reached=%v, want 200", code, reached)
		}
	})
}

// TestAuthMiddleware_AMintedTokenIsCheckedFromAPausedAddress: a minted token
// cannot be guessed, so a pause earned by a hand-set secret's guesses must not
// refuse the people who share the address (RFC JB Q3).
func TestAuthMiddleware_AMintedTokenIsCheckedFromAPausedAddress(t *testing.T) {
	s, st := tokenAuthServer(t, throttleTestLegacy)
	s.tokenCache = newTokenCache(time.Minute)
	minted, _, err := auth.MintToken()
	if err != nil {
		t.Fatal(err)
	}
	seedToken(t, st, minted, "acme", "alice", []string{auth.ScopeAdmin}, time.Time{})
	const src = "203.0.113.11"
	pauseSource(s, src)
	if code, reached := through(s, bearerReq(src, minted)); code != http.StatusOK || !reached {
		t.Errorf("a valid minted token: status %d reached=%v, want 200", code, reached)
	}
	unknown, _, err := auth.MintToken()
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := through(s, bearerReq(src, unknown)); code != http.StatusUnauthorized {
		t.Errorf("an unknown minted token: status %d, want 401", code)
	}
	if h, err := s.hasher(); err != nil {
		t.Fatal(err)
	} else if _, _, cached := s.tokenCache.get(h.Hash(unknown)); cached {
		t.Error("an unknown minted token took a place in the token cache")
	}
	if code, _ := through(s, bearerReq(src, throttleTestLegacy)); code != http.StatusTooManyRequests {
		t.Errorf("the hand-set secret: status %d, want 429", code)
	}
}

// TestBearerRefusals_TakeTheMinimumTime: how long a refusal takes does not say
// why it was refused; an accepted request does not wait.
func TestBearerRefusals_TakeTheMinimumTime(t *testing.T) {
	s, st, _ := sessionTestServer(t, throttleTestLegacy)
	expired, _, err := auth.MintToken()
	if err != nil {
		t.Fatal(err)
	}
	seedToken(t, st, expired, "acme", "alice", []string{auth.ScopeUser}, time.Now().Add(-time.Hour))
	const paused = "203.0.113.12"
	pauseSource(s, paused)
	malformed := bearerReq("203.0.113.13", "")
	malformed.Header.Set("Authorization", "Basic abc")
	api := func(r *http.Request) func() int {
		return func() int { code, _ := through(s, r); return code }
	}
	for name, c := range map[string]struct {
		do   func() int
		want int
	}{
		"unknown":        {api(bearerReq("203.0.113.13", "wrong-guess")), 401},
		"retired":        {api(bearerReq("203.0.113.13", expired)), 401},
		"malformed":      {api(malformed), 401},
		"paused address": {api(bearerReq(paused, throttleTestLegacy)), 429},
		"paste login":    {func() int { return doLogin(t, s, loginReq("wrong-guess")).Code }, 401},
	} {
		began := time.Now()
		code := c.do()
		if took := time.Since(began); code != c.want || took < authguard.MinRefusal {
			t.Errorf("%s: status %d after %v, want %d after at least %v", name, code, took, c.want, authguard.MinRefusal)
		}
	}
	began := time.Now()
	if code, _ := through(s, bearerReq("203.0.113.13", throttleTestLegacy)); code != http.StatusOK {
		t.Fatalf("the right secret: status %d", code)
	}
	if took := time.Since(began); took >= authguard.MinRefusal && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
		t.Errorf("an accepted request took %v: it was held", took)
	}
}

// pauseSource makes src a paused address, without holding each refusal.
func pauseSource(s *Server, src string) {
	for range authguard.FailureLimit {
		s.AuthGuard().After(context.Background(), &authguard.Attempt{Surface: authguard.SurfaceHTTP, Source: src, Credential: "x"}, false)
	}
}
