package http

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

const (
	startsProxy    = "10.0.0.2:1000"
	startsFlooder  = "198.51.100.7"
	startsNeighbor = "203.0.113.9"
)

// via makes r come from the unlisted proxy, which names client.
func via(r *http.Request, client string) *http.Request {
	r.RemoteAddr = startsProxy
	r.Header.Set("X-Forwarded-For", client)
	return r
}

// floodLogins uses up one client's login starts through the unlisted proxy.
func floodLogins(t *testing.T, s *Server) {
	t.Helper()
	r := via(httptest.NewRequest(http.MethodGet, "/", nil), startsFlooder)
	for i := range loginStartLimit {
		if !s.loginStartAllowed(r.Context(), r) {
			t.Fatalf("start %d refused", i+1)
		}
	}
}

// The client a proxy names, with the port some proxies add. Two copies of the
// header are one list, and a name that is no address is no client.
func TestClaimedClient_ReadsTheLastHopWithOrWithoutAPort(t *testing.T) {
	s, _, _ := sessionTestServer(t, "legacy")
	for _, c := range []struct {
		xff  []string
		want string
	}{
		{[]string{"198.51.100.7"}, "198.51.100.7"},
		{[]string{"192.0.2.1, 198.51.100.7"}, "198.51.100.7"},
		{[]string{"192.0.2.1", "198.51.100.7"}, "198.51.100.7"},
		{[]string{"198.51.100.7:51234"}, "198.51.100.7"},
		{[]string{"[2001:db8::1]:443"}, "2001:db8::1"},
		{[]string{"2001:db8::1"}, "2001:db8::1"},
		{[]string{"::ffff:198.51.100.7"}, "198.51.100.7"},
		{[]string{"198.51.100.7, unknown"}, ""},
		{[]string{""}, ""},
		{nil, ""},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = startsProxy
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := s.claimedClient(r); got != c.want {
			t.Errorf("%q: %q, want %q", c.xff, got, c.want)
		}
	}
}

// One IPv6 host usually holds a whole /64, so its addresses share a count.
func TestStartAllowed_TwoAddressesOfOneIPv6NetworkShareACount(t *testing.T) {
	s, _, _ := sessionTestServer(t, "legacy")
	l := startLimit{name: "t", window: time.Minute, perClient: 2, perPeer: 20}
	allowed := func(client string) bool {
		r := via(httptest.NewRequest(http.MethodGet, "/", nil), client)
		return s.startAllowed(r.Context(), r, l)
	}
	if !allowed("2001:db8:1:2::1") || !allowed("2001:db8:1:2::2") {
		t.Fatal("refused within the limit")
	}
	if allowed("2001:db8:1:2:ffff::3") {
		t.Error("a third address of the /64 has a count of its own")
	}
	if !allowed("2001:db8:1:3::1") {
		t.Error("another /64 was refused")
	}
}

// Behind a listed proxy the client is the one sourceIP reads, under the plain
// limit: the peer's ten times higher one is never in play.
func TestStartAllowed_AListedProxysClientHasOnlyItsOwnLimit(t *testing.T) {
	s, _, _ := sessionTestServer(t, "legacy")
	s.cfg().ResolvedAuth.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.2/32")}
	l := startLimit{name: "t", window: time.Minute, perClient: 2, perPeer: 3}
	allowed := func(client string) bool {
		r := via(httptest.NewRequest(http.MethodGet, "/", nil), client)
		if got := s.claimedClient(r); got != "" {
			t.Fatalf("a listed proxy's client is taken as a claim: %q", got)
		}
		return s.startAllowed(r.Context(), r, l)
	}
	for _, client := range []string{"198.51.100.1", "198.51.100.2", "198.51.100.3"} {
		if !allowed(client) || !allowed(client) {
			t.Errorf("%s refused within its limit: the proxy's address was counted", client)
		}
		if allowed(client) {
			t.Errorf("%s allowed over its limit", client)
		}
	}
}

// Every way to start a sign-in: behind an unlisted proxy one client uses up
// its own starts and nobody else's.
func TestSignInStarts_OneClientOfAnUnlistedProxyLeavesTheOthersTheirs(t *testing.T) {
	check := func(t *testing.T, start func(client string) (ok bool, answer string)) {
		t.Helper()
		if ok, answer := start(startsFlooder); ok {
			t.Fatalf("the flooder is over the limit, yet allowed: %s", answer)
		}
		if ok, answer := start(startsNeighbor); !ok {
			t.Fatalf("another client of the proxy was refused: %s", answer)
		}
	}
	t.Run("passkey", func(t *testing.T) {
		f := newPasskeyFixture(t)
		floodLogins(t, f.srv)
		check(t, func(client string) (bool, string) {
			r := via(httptest.NewRequest(http.MethodPost, "/v1/_auth/passkey/keys/begin", strings.NewReader("{}")), client)
			r.SetPathValue("gate", "keys")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set(uiRequestHeader, "1")
			r.Header.Set("User-Agent", testUA)
			rec := httptest.NewRecorder()
			f.srv.handlePasskeyLoginBegin(rec, r)
			return rec.Code == http.StatusOK, rec.Body.String()
		})
	})
	t.Run("account link", func(t *testing.T) {
		f, c, subject := linkFixture(t, config.AuthIdentityMap{Tenant: "acme"})
		floodLogins(t, f.s)
		check(t, func(client string) (bool, string) {
			rec, redirect := f.startLink(t, via(linkReq(c, subject, `{"gate":"idp"}`), client))
			return rec.Code == http.StatusOK && redirect != "", rec.Body.String()
		})
	})
	t.Run("app with a gate hint", func(t *testing.T) {
		f, _ := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
		floodLogins(t, f.s)
		check(t, func(client string) (bool, string) {
			q := appAuthorizeParams(hinted("idp"))
			rec := httptest.NewRecorder()
			f.s.handleOAuthAuthorize(rec, via(httptest.NewRequest(http.MethodGet, "/v1/_oauth/authorize?"+q.Encode(), nil), client))
			return cookieNamed(rec, loginCookiePlain) != nil, rec.Header().Get("Location")
		})
	})
	t.Run("app", func(t *testing.T) {
		f := newAppFixture(t, "tenant")
		authorize := func(client string) (bool, string) {
			q := appAuthorizeParams()
			rec := httptest.NewRecorder()
			f.s.handleOAuthAuthorize(rec, via(httptest.NewRequest(http.MethodGet, "/v1/_oauth/authorize?"+q.Encode(), nil), client))
			return rec.Code != http.StatusTooManyRequests, rec.Body.String()
		}
		for i := range oauthThrottleLimit {
			if ok, answer := authorize(startsFlooder); !ok {
				t.Fatalf("request %d refused: %s", i+1, answer)
			}
		}
		check(t, authorize)
	})
	t.Run("device", func(t *testing.T) {
		s, _, _ := deviceServer(t)
		start := func(client string) (bool, string) {
			rec := httptest.NewRecorder()
			s.handleDeviceAuthorize(rec, via(formReq("/v1/_auth/device", url.Values{"client_id": {"loomcycle-cli"}}, ""), client))
			return rec.Code == http.StatusOK, rec.Body.String()
		}
		for i := range deviceStartLimit {
			if ok, answer := start(startsFlooder); !ok {
				t.Fatalf("start %d refused: %s", i+1, answer)
			}
		}
		check(t, start)
	})
}

// The token endpoint takes a client's secret, so a client an unlisted proxy
// names gets no count of its own there: whoever makes names up would have
// unlimited guesses.
func TestOAuthToken_AnUnlistedProxysNamedClientsShareOneCount(t *testing.T) {
	f := newAppFixture(t, "tenant")
	token := func(client string) int {
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"lcrt_nope"}, "client_id": {"board"}}
		rec := httptest.NewRecorder()
		f.s.handleOAuthToken(rec, via(formReq("/v1/_oauth/token", form, ""), client))
		return rec.Code
	}
	r := via(httptest.NewRequest(http.MethodPost, "/", nil), startsFlooder)
	for range oauthThrottleLimit {
		f.s.oauthAllowed(r.Context(), r, "board")
	}
	if code := token(startsNeighbor); code != http.StatusTooManyRequests {
		t.Fatalf("a newly named client = %d, want 429", code)
	}
}

// Requests that arrive together draw one warning between them.
func TestClientSource_ParallelRequestsLogOneWarning(t *testing.T) {
	var (
		mu  sync.Mutex
		buf bytes.Buffer
	)
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	s, _, _ := sessionTestServer(t, "legacy")
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { s.clientSource(via(httptest.NewRequest(http.MethodGet, "/", nil), startsFlooder)) })
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if n := strings.Count(buf.String(), "setting=auth.trusted_proxies"); n != 1 {
		t.Fatalf("%d warnings, want 1:\n%s", n, buf.String())
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
