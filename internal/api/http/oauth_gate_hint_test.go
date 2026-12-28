package http

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authgate/codeflow"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// sessionHashOfCookie is the session row key behind a session cookie.
func sessionHashOfCookie(t *testing.T, c *http.Cookie) string {
	t.Helper()
	if c == nil {
		t.Fatal("no session cookie")
	}
	id, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		t.Fatal(err)
	}
	return sessionHash(id)
}

// An app sign-in with a gate hint (authorize ?gate=): the hinted OIDC gate's
// login starts at authorize, and its callback issues the app's code.

// newHintFixture is an OIDC fixture (gate "idp") with the config client
// "board" of the app fixture; gates sets its allowed_gates (nil: every gate).
func newHintFixture(t *testing.T, m config.AuthIdentityMap, gates []string) (*oidcFixture, *appFixture) {
	t.Helper()
	f := newOIDCFixture(t, m, nil)
	cl, err := config.ResolveAppClient("test", "board", config.AuthClientConfig{Kind: "public",
		RedirectURIs: []string{appTestRedirect, "http://127.0.0.1/cb"}, AllowedGates: gates})
	if err != nil {
		t.Fatal(err)
	}
	f.s.cfg().ResolvedAuth.Clients = []config.AppClient{cl}
	return f, &appFixture{s: f.s, st: f.st, sink: f.sink}
}

func hinted(gate string) func(url.Values) {
	return func(v url.Values) { v.Set("gate", gate) }
}

// hintStart runs authorize with a gate hint and no session, and returns the
// response and the login cookie it set.
func hintStart(t *testing.T, af *appFixture, mut ...func(url.Values)) (*httptest.ResponseRecorder, *http.Cookie) {
	t.Helper()
	rec := af.authorize(t, appAuthorizeParams(append([]func(url.Values){hinted("idp")}, mut...)...), false)
	return rec, cookieNamed(rec, loginCookiePlain)
}

// hintLogin runs a whole hinted sign-in and returns the callback's response.
func hintLogin(t *testing.T, f *oidcFixture, af *appFixture) *httptest.ResponseRecorder {
	t.Helper()
	rec, lc := hintStart(t, af)
	if rec.Code != http.StatusSeeOther || lc == nil {
		t.Fatalf("hinted authorize = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	return f.complete(t, f.authorize(t, rec.Header().Get("Location")), lc)
}

func TestOAuthGateHint_StartsTheAllowedRedirectGateWithTheAppRequestServerSide(t *testing.T) {
	f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, []string{"idp"})
	rec, lc := hintStart(t, af)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), f.p.Server.URL) || lc == nil {
		t.Fatalf("hinted authorize = %d %q (login cookie %v)", rec.Code, loc, lc)
	}
	// Nothing of the app request rides through the provider.
	if s := loc.String(); strings.Contains(s, "board.example") || strings.Contains(s, "st-1") {
		t.Fatalf("the app request leaked into the provider URL: %s", s)
	}
	row, err := f.st.AuthLoginStateConsume(context.Background(), codeflow.StateHash(loc.Query().Get("state")), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if row.Purpose != store.LoginPurposeApp || row.Gate != "idp" || row.AppClientID != "board" ||
		row.AppRedirectURI != appTestRedirect || row.AppCodeChallenge != pkceChallenge(appTestVerifier) || row.AppState != "st-1" {
		t.Fatalf("state row = %+v", row)
	}
}

func TestOAuthGateHint_CallbackIssuesACodeBoundToTheNewSessionAndGate(t *testing.T) {
	f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
	rec := hintLogin(t, f, af)
	q := appRedirect(t, rec)
	if q.Get("code") == "" || q.Get("state") != "st-1" || q.Get("iss") != "https://lc.example" || q.Get("error") != "" {
		t.Fatalf("app redirect = %v", q)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("headers = %v", rec.Header())
	}
	// The person is signed in to the Web UI too, as after any gate login.
	sc := cookieNamed(rec, sessionCookiePlain)
	if sc == nil || sc.Value == "" {
		t.Fatal("no Web UI session")
	}
	if ev := lastEvent(t, f.sink, "oauth_code_issued"); ev.AuthGate != "idp" || ev.AuthClient != "board" || ev.ActorSubject != "idp:u-1" {
		t.Fatalf("oauth_code_issued = %+v", ev)
	}
	// Bound to the PKCE challenge and the redirect URI.
	if r, _ := af.exchange(t, q.Get("code"), func(v url.Values) { v.Set("code_verifier", appTestVerifier+"x") }); r.Code != http.StatusBadRequest {
		t.Fatalf("wrong verifier = %d", r.Code)
	}
	// A fresh code exchanges at the token endpoint as any other.
	q = appRedirect(t, hintLogin(t, f, af))
	ex, body := af.exchange(t, q.Get("code"))
	if ex.Code != http.StatusOK {
		t.Fatalf("exchange = %d %s", ex.Code, ex.Body.String())
	}
	code, me := af.bearerMe(t, body["access_token"].(string))
	if a, _ := me["auth"].(map[string]any); code != http.StatusOK || me["subject"] != "idp:u-1" || a["gate"] != "idp" || a["app"] != "board" {
		t.Fatalf("me = %d %v", code, me)
	}
	// Bound to the session the callback created: signing it out voids an
	// unexchanged code.
	rec = hintLogin(t, f, af)
	q = appRedirect(t, rec)
	if _, err := f.st.UISessionRevoke(context.Background(), sessionHashOfCookie(t, cookieNamed(rec, sessionCookiePlain)), time.Now()); err != nil {
		t.Fatal(err)
	}
	if ex, _ := af.exchange(t, q.Get("code")); ex.Code != http.StatusBadRequest {
		t.Fatalf("code of an ended session = %d", ex.Code)
	}
}

func TestOAuthGateHint_RefusedSignInsGoBackToTheAppWithoutACode(t *testing.T) {
	ctx := context.Background()
	cases := map[string]struct {
		m     config.AuthIdentityMap
		setup func(t *testing.T, f *oidcFixture, af *appFixture)
		desc  string
	}{
		"pending": {m: config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto,
			NewUser: config.AuthNewUser{AccessMode: "isolated", Status: "pending"}}, desc: "pending"},
		"unknown under provision known": {m: config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionKnown}},
		"disabled": {m: config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto},
			setup: func(t *testing.T, f *oidcFixture, af *appFixture) {
				appRedirect(t, hintLogin(t, f, af)) // provisions idp:u-1
				off := "disabled"
				if err := f.st.UserUpdate(ctx, "acme", "idp:u-1", store.UserPatch{Status: &off}); err != nil {
					t.Fatal(err)
				}
			}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, af := newHintFixture(t, tc.m, nil)
			if tc.setup != nil {
				tc.setup(t, f, af)
			}
			q := appRedirect(t, hintLogin(t, f, af))
			if q.Get("error") != "access_denied" || q.Get("error_description") != tc.desc || q.Get("code") != "" || q.Get("state") != "st-1" {
				t.Fatalf("app redirect = %v", q)
			}
		})
	}
	// The provider's own refusal (the person is not assigned to the app).
	t.Run("provider access_denied", func(t *testing.T) {
		f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
		rec, lc := hintStart(t, af)
		loc, _ := url.Parse(rec.Header().Get("Location"))
		cb := "?" + url.Values{"error": {"access_denied"}, "state": {loc.Query().Get("state")}}.Encode()
		q := appRedirect(t, f.complete(t, cb, lc))
		if q.Get("error") != "access_denied" || q.Get("code") != "" {
			t.Fatalf("app redirect = %v", q)
		}
	})
}

// RFC FL D10 holds on the hinted path too: a tenant's client never gets a
// code for another tenant's person, and the person learns why on loomcycle's
// page, not the app's.
func TestOAuthGateHint_AnotherTenantsPersonStopsOnLoomcyclesPage(t *testing.T) {
	f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
	f.s.cfg().ResolvedAuth.Clients[0].TenantID = "globex"
	rec := hintLogin(t, f, af)
	if rec.Code != http.StatusForbidden || rec.Header().Get("Location") != "" {
		t.Fatalf("wrong tenant = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if ev := lastEvent(t, f.sink, "oauth_refused"); ev.AuthReason != "tenant" {
		t.Fatalf("oauth_refused = %+v", ev)
	}
}

// A hint that names no redirect gate, an unknown gate or a gate the client
// does not allow changes nothing: the login page, exactly as with no hint.
// With a session visible the hint is ignored and the code issued as today.
func TestOAuthGateHint_AnIgnoredHintGoesToTheLoginPage(t *testing.T) {
	f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, []string{"idp", "paste"})
	f.s.cfg().ResolvedAuth.Gates = append(f.s.cfg().ResolvedAuth.Gates, config.AuthGate{Name: "paste", Kind: "token", Label: "Access token"})
	narrow, _ := config.ResolveAppClient("test", "narrow", config.AuthClientConfig{Kind: "public",
		RedirectURIs: []string{appTestRedirect}, AllowedGates: []string{"paste"}})
	f.s.cfg().ResolvedAuth.Clients = append(f.s.cfg().ResolvedAuth.Clients, narrow)
	for name, q := range map[string]url.Values{
		"unknown gate":       appAuthorizeParams(hinted("nope")),
		"not a redirect":     appAuthorizeParams(hinted("paste")),
		"not allowed":        appAuthorizeParams(hinted("idp"), func(v url.Values) { v.Set("client_id", "narrow") }),
		"empty":              appAuthorizeParams(hinted("")),
		"no hint (as today)": appAuthorizeParams(),
	} {
		rec := af.authorize(t, q, false)
		loc, _ := url.Parse(rec.Header().Get("Location"))
		if rec.Code != http.StatusSeeOther || loc.Path != "/ui/login" || loc.Query().Get("oauth") != q.Encode() {
			t.Errorf("%s = %d %q", name, rec.Code, loc)
		}
		if cookieNamed(rec, loginCookiePlain) != nil {
			t.Errorf("%s started a gate login", name)
		}
	}
	// A browser whose session is visible gets its code, hint or not.
	rec, _, _ := f.login(t, "")
	af.cookie = cookieNamed(rec, sessionCookiePlain)
	q := appRedirect(t, af.authorize(t, appAuthorizeParams(hinted("idp")), true))
	if q.Get("code") == "" {
		t.Fatalf("signed-in authorize = %v", q)
	}
}

// A callback the browser did not start (login CSRF, an injected code) has no
// trusted app to go back to: loomcycle's login page, audited, no code.
func TestOAuthGateHint_AStateFromAnotherBrowserNeverReachesTheApp(t *testing.T) {
	f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
	attacker, _ := hintStart(t, af)
	attackerCB := f.authorize(t, attacker.Header().Get("Location"))
	_, victim := hintStart(t, af)
	rec := f.complete(t, attackerCB, victim)
	if code := loginErrorCode(t, rec); code != "login_failed" || cookieNamed(rec, sessionCookiePlain) != nil {
		t.Fatalf("foreign browser = %q", code)
	}
	if ev := lastEvent(t, f.sink, "auth_login_failed"); !strings.Contains(ev.AuthReason, "not bound to this browser") {
		t.Fatalf("auth_login_failed = %+v", ev)
	}
	if countEvents(f.sink, "oauth_code_issued") != 0 {
		t.Fatal("a code was issued")
	}
}

// The client is asked again at the callback: one retired, or one that no
// longer registers the redirect URI, gets no redirect at all.
func TestOAuthGateHint_AClientChangedMeanwhileGetsNoRedirect(t *testing.T) {
	for name, change := range map[string]func(f *oidcFixture){
		"retired": func(f *oidcFixture) { f.s.cfg().ResolvedAuth.Clients = nil },
		"redirect removed": func(f *oidcFixture) {
			f.s.cfg().ResolvedAuth.Clients[0].RedirectURIs = []string{"https://board.example/other"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
			rec, lc := hintStart(t, af)
			cb := f.authorize(t, rec.Header().Get("Location"))
			change(f)
			out := f.complete(t, cb, lc)
			if out.Code != http.StatusBadRequest || out.Header().Get("Location") != "" {
				t.Fatalf("callback = %d %q", out.Code, out.Header().Get("Location"))
			}
			if countEvents(f.sink, "oauth_code_issued") != 0 {
				t.Fatal("a code was issued")
			}
		})
	}
	// A refusal finds the client gone too: no error redirect either.
	f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionKnown}, nil)
	rec, lc := hintStart(t, af)
	cb := f.authorize(t, rec.Header().Get("Location"))
	f.s.cfg().ResolvedAuth.Clients = nil
	if out := f.complete(t, cb, lc); out.Header().Get("Location") != "" {
		t.Fatalf("refusal for a retired client redirected to %q", out.Header().Get("Location"))
	}
}

// A hinted start that cannot go ahead (the per-source start throttle, a
// provider that cannot be reached) goes back to the app, which can retry;
// a server that may not start sessions over this transport (an operator's
// misconfiguration) stays on loomcycle's page.
func TestOAuthGateHint_AFailedStartGoesBackToTheApp(t *testing.T) {
	t.Run("throttled", func(t *testing.T) {
		f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
		if rec, lc := hintStart(t, af); rec.Code != http.StatusSeeOther || lc == nil {
			t.Fatalf("first start refused: %d %q", rec.Code, rec.Header().Get("Location"))
		}
		// The rest of the address's starts come from the login page: as many
		// hinted ones would meet authorize's own throttle first.
		for i := 1; i < loginStartLimit; i++ {
			if rec := f.start(t, "", ""); cookieNamed(rec, loginCookiePlain) == nil {
				t.Fatalf("start %d refused: %d %q", i, rec.Code, rec.Header().Get("Location"))
			}
		}
		rec, lc := hintStart(t, af)
		q := appRedirect(t, rec)
		if q.Get("error") != "temporarily_unavailable" || q.Get("state") != "st-1" || q.Get("iss") != "https://lc.example" || lc != nil {
			t.Fatalf("throttled start = %v (login cookie %v)", q, lc)
		}
	})
	t.Run("provider unreachable", func(t *testing.T) {
		f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
		f.p.Close()
		rec, _ := hintStart(t, af)
		if q := appRedirect(t, rec); q.Get("error") != "temporarily_unavailable" || q.Get("state") != "st-1" {
			t.Fatalf("unreachable provider = %v", q)
		}
	})
	t.Run("insecure transport", func(t *testing.T) {
		f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
		f.s.cfg().ResolvedAuth.Mode = config.AuthModeStrict
		f.s.cfg().Env.PublicURL = ""
		rec, _ := hintStart(t, af)
		if code := loginErrorCode(t, rec); code != "insecure_transport" {
			t.Fatalf("insecure transport = %q", code)
		}
	})
}
