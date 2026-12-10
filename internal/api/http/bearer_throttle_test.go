package http

import (
	"net/http"
	"net/http/httptest"
	"testing"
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
