package http

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// forgeRefresh sends one refresh of an unknown token as the confidential client
// "forge" with the given secret.
func (f *appFixture) forgeRefresh(t *testing.T, secret string) int {
	t.Helper()
	rec, _ := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"lcrt_nope"}},
		"Authorization", basicAuth("forge", secret))
	return rec.Code
}

// An app's server renews all its users' tokens through one address. Before, the
// 301st request in ten minutes was refused, secret or not.
func TestOAuthToken_AProvenClientIsNotHeldToTheAddressLimit(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	for i := 0; i <= oauthThrottleLimit+20; i++ {
		if code := f.forgeRefresh(t, forgeSecret); code != http.StatusBadRequest {
			t.Fatalf("request %d of a client that proved its secret = %d, want 400 (unknown refresh token)", i+1, code)
		}
	}
}

func TestOAuthToken_AProvenClientIsHeldToItsOwnLimit(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	f.s.cfg().Auth.OAuth.ClientRequestsPer10m = 5
	for i := range 5 {
		if code := f.forgeRefresh(t, forgeSecret); code != http.StatusBadRequest {
			t.Fatalf("request %d = %d, want 400", i+1, code)
		}
	}
	if code := f.forgeRefresh(t, forgeSecret); code != http.StatusTooManyRequests {
		t.Fatalf("request past the client's limit = %d, want 429", code)
	}
	// Another client has its own.
	if rec, _ := f.refresh(t, "lcrt_nope"); rec.Code != http.StatusBadRequest {
		t.Fatalf("another client after that = %d, want 400", rec.Code)
	}
}

// Guessing a client's secret is bounded as before, and a right guess after the
// bound is not told apart from a wrong one.
func TestOAuthToken_WrongSecretsAreStillStoppedAtTheAddressLimit(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	for i := range oauthThrottleLimit {
		if code := f.forgeRefresh(t, "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("guess %d = %d, want 401", i+1, code)
		}
	}
	for _, secret := range []string{"wrong", forgeSecret} {
		if code := f.forgeRefresh(t, secret); code != http.StatusTooManyRequests {
			t.Fatalf("after %d wrong secrets = %d, want 429", oauthThrottleLimit, code)
		}
	}
}

// A proven client's requests must not use up the guesses, nor its userinfo
// calls its token requests.
func TestOAuthToken_AClientsUserinfoCallsDoNotUseUpItsTokenRequests(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	r, err := http.NewRequest(http.MethodGet, "/v1/_oauth/userinfo", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.RemoteAddr = "192.0.2.1:1234" // httptest's
	for range oauthThrottleLimit + 1 {
		f.s.oauthAllowed(r.Context(), r, "forge")
	}
	if code := f.forgeRefresh(t, forgeSecret); code != http.StatusBadRequest {
		t.Fatalf("a token request after the client's userinfo limit = %d, want 400", code)
	}
}

// Guesses sent together are bounded too: each is counted before the next ones
// are checked, so a burst learns little more than the limit allows.
func TestOAuthToken_ABurstOfWrongSecretsIsStoppedNearTheLimit(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	const burst = oauthThrottleLimit + 200
	codes := make(chan int, burst)
	var wg sync.WaitGroup
	for range burst {
		wg.Go(func() {
			r := httptest.NewRequest(http.MethodPost, "/v1/_oauth/token", strings.NewReader("grant_type=refresh_token&refresh_token=lcrt_nope"))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Authorization", basicAuth("forge", "wrong"))
			rec := httptest.NewRecorder()
			f.s.handleOAuthToken(rec, r)
			codes <- rec.Code
		})
	}
	wg.Wait()
	close(codes)
	told := 0
	for c := range codes {
		if c == http.StatusUnauthorized {
			told++
		} else if c != http.StatusTooManyRequests {
			t.Fatalf("a wrong secret in a burst = %d", c)
		}
	}
	if told > oauthThrottleLimit {
		t.Fatalf("%d guesses of a burst were answered as wrong, want at most %d", told, oauthThrottleLimit)
	}
	if code := f.forgeRefresh(t, forgeSecret); code != http.StatusTooManyRequests {
		t.Fatalf("the right secret after the burst = %d, want 429", code)
	}
}
