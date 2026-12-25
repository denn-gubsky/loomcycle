package http

import (
	"net/http"
	"net/http/httptest"
	"testing"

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
// (A-7): once a source address has sent bearerFailureLimit wrong bearers, its
// next request is refused with 429 before any compare, a right bearer
// included; another address is unaffected, and requests that present no
// bearer are not counted.
func TestAuthMiddleware_FailedBearersFromOneSourceAreThrottled(t *testing.T) {
	s, _ := tokenAuthServer(t, throttleTestLegacy)
	const attacker, owner, browser = "203.0.113.7", "198.51.100.4", "192.0.2.9"
	for i := 0; i < bearerFailureLimit; i++ {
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
	for i := 0; i < 2*bearerFailureLimit; i++ {
		through(s, bearerReq(browser, ""))
	}
	if code, _ := through(s, bearerReq(browser, throttleTestLegacy)); code != http.StatusOK {
		t.Fatalf("requests with no bearer were counted: status %d", code)
	}
}

// TestUILogin_FailedPastesFromOneSourceAreThrottled: the paste login is the
// same guess as a bearer and shares its count.
func TestUILogin_FailedPastesFromOneSourceAreThrottled(t *testing.T) {
	s, _, _ := sessionTestServer(t, throttleTestLegacy)
	from := func(r *http.Request) { r.RemoteAddr = "203.0.113.8:40000" }
	for i := 0; i < bearerFailureLimit; i++ {
		if rec := doLogin(t, s, loginReq("wrong-guess", from)); rec.Code != http.StatusUnauthorized {
			t.Fatalf("paste %d: status %d, want 401", i+1, rec.Code)
		}
	}
	if rec := doLogin(t, s, loginReq(throttleTestLegacy, from)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a right token from the throttled source: status %d, want 429", rec.Code)
	}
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
			s, _ := tokenAuthServer(t, throttleTestLegacy)
			req := func(secret string) *http.Request {
				r := bearerReq("203.0.113.9", "")
				present(r, secret)
				return r
			}
			for i := 0; i < bearerFailureLimit; i++ {
				if code, _ := through(s, req("wrong-guess")); code != http.StatusUnauthorized {
					t.Fatalf("guess %d: status %d, want 401", i+1, code)
				}
			}
			if code, reached := through(s, req(throttleTestLegacy)); code != http.StatusTooManyRequests || reached {
				t.Fatalf("a right secret from the throttled source: status %d reached=%v, want 429 unreached", code, reached)
			}
		})
	}
}

// TestAuthMiddleware_ASessionCookieIsNotThrottled: the throttle paces guesses
// of the bearer secret only. A browser signed in with a session keeps working
// from a source that is throttled for bearers.
func TestAuthMiddleware_ASessionCookieIsNotThrottled(t *testing.T) {
	s, _, _ := sessionTestServer(t, throttleTestLegacy)
	from := func(r *http.Request) { r.RemoteAddr = "203.0.113.10:40000" }
	c := mustSession(t, s, throttleTestLegacy, from)
	for i := 0; i < bearerFailureLimit; i++ {
		through(s, bearerReq("203.0.113.10", "wrong-guess"))
	}
	if code, _ := through(s, bearerReq("203.0.113.10", throttleTestLegacy)); code != http.StatusTooManyRequests {
		t.Fatalf("precondition: the source is not throttled (status %d)", code)
	}
	if code, reached := through(s, sessionReq(http.MethodGet, "/v1/_routing", c, from)); code != http.StatusOK || !reached {
		t.Fatalf("the signed-in session from the throttled source: status %d reached=%v, want 200", code, reached)
	}
}

// TestWorkerBearerThrottle_HasItsOwnCount: a worker retrying a stale secret
// blocks its address on the worker endpoint, never the API clients beside it.
func TestWorkerBearerThrottle_HasItsOwnCount(t *testing.T) {
	s, _ := tokenAuthServer(t, throttleTestLegacy)
	const src = "203.0.113.7"
	w := s.WorkerBearerThrottle()
	for i := 0; i < bearerFailureLimit; i++ {
		if w.IsBlocked(src) {
			t.Fatalf("blocked after %d failures", i)
		}
		w.RecordFailure(t.Context(), src)
	}
	if !w.IsBlocked(src) {
		t.Error("the worker endpoint's count never blocks")
	}
	if s.BearerThrottled(src) {
		t.Error("a worker's failures blocked the API")
	}
}
