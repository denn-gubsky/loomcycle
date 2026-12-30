package http

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// appBrowser drives authorize with the cookies a browser would hold.
type appBrowser struct {
	f       *appFixture
	cookies map[string]*http.Cookie
}

func (b *appBrowser) keep(cs ...*http.Cookie) {
	for _, c := range cs {
		if c.Secure { // these requests are plain HTTP, where a browser drops it
			continue
		}
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
			continue
		}
		b.cookies[c.Name] = c
	}
}

func (b *appBrowser) send(r *http.Request) *http.Request {
	r.Header.Set("User-Agent", testUA)
	for _, c := range b.cookies {
		r.AddCookie(c)
	}
	return r
}

// authorize follows one request and reports the code it was answered with, ""
// when it was sent to the login page.
func (b *appBrowser) authorize(t *testing.T, rawQuery string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	b.f.s.handleOAuthAuthorize(rec, b.send(httptest.NewRequest(http.MethodGet, "/v1/_oauth/authorize?"+rawQuery, nil)))
	b.keep(rec.Result().Cookies()...)
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || err != nil {
		t.Fatalf("authorize = %d %s", rec.Code, rec.Body.String())
	}
	if c := loc.Query().Get("code"); c != "" {
		return c
	}
	if loc.Path != "/ui/login" || loc.Query().Get("oauth") != rawQuery {
		t.Fatalf("authorize went to %s, want the login page with the same query", loc)
	}
	return ""
}

func (b *appBrowser) mustSignInAgain(rawQuery string) bool {
	path := "/ui/login-config.json?" + url.Values{"oauth": {rawQuery}}.Encode()
	lc := b.f.s.loginConfig(b.send(httptest.NewRequest(http.MethodGet, path, nil)))
	return lc.App != nil && lc.App.SignInAgain
}

func (b *appBrowser) signIn(t *testing.T) {
	t.Helper()
	c, _ := identityLoginSession(t, b.f.s, "100", time.Now())
	b.keep(c)
}

func rpParams() url.Values {
	return url.Values{"response_type": {"code"}, "client_id": {"rp"}, "redirect_uri": {rpRedirect}, "state": {"s"},
		"code_challenge": {pkceChallenge(appTestVerifier)}, "code_challenge_method": {"S256"}, "scope": {"openid"}, "nonce": {rpNonce}}
}

func TestOAuthPrompt_ACodeNeedsASignInMadeAfterTheAppAsked(t *testing.T) {
	for _, client := range []struct {
		name   string
		params func() url.Values
	}{{"plain", func() url.Values { return appAuthorizeParams() }}, {"oidc", rpParams}} {
		for _, prompt := range []string{"login", "select_account", "login select_account"} {
			t.Run(client.name+"/"+prompt, func(t *testing.T) {
				f := newAppFixture(t, "tenant")
				f.withOIDC(t)
				b := &appBrowser{f: f, cookies: map[string]*http.Cookie{f.cookie.Name: f.cookie}}
				q := client.params()
				if b.authorize(t, q.Encode()) == "" {
					t.Fatal("without prompt the browser's session no longer answers at once")
				}
				q.Set("prompt", prompt)
				raw := q.Encode()

				for range 2 { // going back and forth changes nothing
					if b.authorize(t, raw) != "" {
						t.Fatal("a session from before the request got a code")
					}
					if !b.mustSignInAgain(raw) {
						t.Fatal("the login page may continue with the old session")
					}
				}
				b.signIn(t)
				if b.mustSignInAgain(raw) {
					t.Fatal("the login page still asks after a new sign-in")
				}
				if b.authorize(t, raw) == "" {
					t.Fatal("a new sign-in got no code")
				}
				if b.authorize(t, raw) != "" {
					t.Fatal("the same request got a second code from one sign-in")
				}
			})
		}
	}
}

// The browser rewrites a query on its way through the login page: other order,
// other escapes. It is the same request.
func TestOAuthPrompt_TheRequestIsKnownByItsParametersNotItsSpelling(t *testing.T) {
	f := newAppFixture(t, "tenant")
	b := &appBrowser{f: f, cookies: map[string]*http.Cookie{}}
	q := appAuthorizeParams(func(v url.Values) { v.Set("prompt", "login"); v.Set("state", "a'b c") })
	b.authorize(t, q.Encode())
	b.signIn(t)
	parts := strings.Split(strings.ReplaceAll(strings.ReplaceAll(q.Encode(), "+", "%20"), "%27", "'"), "&")
	parts[0], parts[len(parts)-1] = parts[len(parts)-1], parts[0]
	if b.authorize(t, strings.Join(parts, "&")) == "" {
		t.Fatal("the same request spelled differently got no code")
	}
}

// A mark is for one request in one browser.
func TestOAuthPrompt_AMarkDoesNotServeAnotherRequestOrBrowser(t *testing.T) {
	f := newAppFixture(t, "tenant")
	b := &appBrowser{f: f, cookies: map[string]*http.Cookie{}}
	ask := func(state string) string {
		return appAuthorizeParams(func(v url.Values) { v.Set("prompt", "login"); v.Set("state", state) }).Encode()
	}
	b.authorize(t, ask("one"))
	b.signIn(t)
	if b.authorize(t, ask("two")) != "" {
		t.Error("a sign-in made for one request answered another")
	}
	other := &appBrowser{f: f, cookies: map[string]*http.Cookie{f.cookie.Name: f.cookie}}
	if other.authorize(t, ask("one")) != "" {
		t.Error("a browser with no mark got a code")
	}
}

// Another site can send a person to such a link. It must not sign them out.
func TestOAuthPrompt_TheRequestLeavesTheSessionStanding(t *testing.T) {
	f := newAppFixture(t, "tenant")
	b := &appBrowser{f: f, cookies: map[string]*http.Cookie{f.cookie.Name: f.cookie}}
	b.authorize(t, appAuthorizeParams(func(v url.Values) { v.Set("prompt", "login") }).Encode())
	if b.authorize(t, appAuthorizeParams().Encode()) == "" {
		t.Fatal("asking for a new sign-in ended the old session")
	}
}

// The mark follows the session cookie's transport rule: Secure and __Host- over
// HTTPS; neither over plain HTTP, where a browser would drop it and the person
// would be sent back to the login page every time.
func TestOAuthPrompt_TheMarksCookieFollowsTheTransport(t *testing.T) {
	f := newAppFixture(t, "tenant")
	q := appAuthorizeParams(func(v url.Values) { v.Set("prompt", "login") }).Encode()
	for _, tc := range []struct {
		target, name string
		secure       bool
	}{{"http://192.168.1.5:8787", freshCookiePlain, false}, {"https://lc.example", freshCookieSecure, true}} {
		rec := httptest.NewRecorder()
		f.s.handleOAuthAuthorize(rec, httptest.NewRequest(http.MethodGet, tc.target+"/v1/_oauth/authorize?"+q, nil))
		c := cookieNamed(rec, tc.name)
		if c == nil || c.Secure != tc.secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
			t.Errorf("%s: cookie = %+v", tc.target, c)
		}
	}
}

// A plain client's other prompts were always ignored and still are.
func TestOAuthPrompt_APlainClientsOtherValuesAreIgnored(t *testing.T) {
	f := newAppFixture(t, "tenant")
	b := &appBrowser{f: f, cookies: map[string]*http.Cookie{f.cookie.Name: f.cookie}}
	for _, p := range []string{"none", "consent", "login none"} {
		if b.authorize(t, appAuthorizeParams(func(v url.Values) { v.Set("prompt", p) }).Encode()) == "" {
			t.Errorf("prompt=%s: no code", p)
		}
	}
}

func TestOAuthPrompt_AGateHintAsksTheProviderEvenWithASession(t *testing.T) {
	f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
	signedIn := cookieNamed(hintLogin(t, f, af), sessionCookiePlain)
	af.cookie = signedIn
	q := appAuthorizeParams(hinted("idp"))
	if appRedirect(t, af.authorize(t, q, true)).Get("code") == "" {
		t.Fatal("without prompt the session no longer answers a hinted request")
	}
	q.Set("prompt", "select_account")
	rec := af.authorize(t, q, true)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if !strings.HasPrefix(loc.String(), f.p.Server.URL) || loc.Query().Get("prompt") != "select_account" {
		t.Fatalf("hinted authorize went to %s, want the provider with prompt=select_account", loc)
	}
	done := f.complete(t, f.authorize(t, loc.String()), cookieNamed(rec, loginCookiePlain))
	if appRedirect(t, done).Get("code") == "" {
		t.Fatalf("the callback issued no code: %s", done.Header().Get("Location"))
	}
}

// From the login page the provider is told too: the page's gate link names
// only where to return.
func TestOAuthPrompt_TheLoginPagesGatePassesItToTheProvider(t *testing.T) {
	for returnTo, want := range map[string]string{
		"/ui/login?" + url.Values{"oauth": {"client_id=board&prompt=login"}}.Encode():   "login",
		"/ui/login?" + url.Values{"oauth": {"client_id=board&prompt=consent"}}.Encode(): "",
		"/ui/login?" + url.Values{"oauth": {"client_id=board"}}.Encode():                "",
		"/ui/account?oauth=prompt%3Dlogin":                                              "",
		"/ui/":                                                                          "",
	} {
		if got := returnToPrompt(returnTo); got != want {
			t.Errorf("returnToPrompt(%q) = %q, want %q", returnTo, got, want)
		}
	}
	f, _ := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
	r := httptest.NewRequest(http.MethodGet, "/v1/_auth/login/idp?"+url.Values{
		"return_to": {"/ui/login?" + url.Values{"oauth": {"prompt=login"}}.Encode()}}.Encode(), nil)
	r.SetPathValue("gate", "idp")
	rec := httptest.NewRecorder()
	f.s.handleRedirectLogin(rec, r)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if loc.Query().Get("prompt") != "login" || loc.Query().Get("max_age") != "" {
		t.Fatalf("login start went to %s, want prompt=login", loc)
	}
}

// A sign-in started from the page a refusal returned to asks the provider for
// another account; a first one does not, and an app's prompt=login stays.
func TestRedirectLogin_ASecondTryAsksForAnotherAccount(t *testing.T) {
	f, _ := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
	app := func(q string) string { return "/ui/login?" + url.Values{"oauth": {q}}.Encode() }
	for _, c := range []struct {
		name, returnTo, another, reauth, want, maxAge string
	}{
		{name: "first try"},
		{name: "console", another: "1", want: "login"},
		{name: "another value", another: "yes"},
		{name: "app", returnTo: app("client_id=board"), another: "1", want: "login"},
		{name: "app's select_account, first try", returnTo: app("prompt=select_account"), want: "select_account"},
		// "login" here is the generic preset's reading of another_account.
		{name: "app's select_account", returnTo: app("prompt=select_account"), another: "1", want: "login"},
		{name: "app's login", returnTo: app("prompt=login"), another: "1", want: "login"},
		{name: "reauth", another: "1", reauth: "1", want: "login", maxAge: "0"},
	} {
		q := url.Values{"return_to": {c.returnTo}, "another_account": {c.another}, "reauth": {c.reauth}}
		r := httptest.NewRequest(http.MethodGet, "/v1/_auth/login/idp?"+q.Encode(), nil)
		r.SetPathValue("gate", "idp")
		rec := httptest.NewRecorder()
		f.s.handleRedirectLogin(rec, r)
		loc, _ := url.Parse(rec.Header().Get("Location"))
		if !strings.HasPrefix(loc.String(), f.p.Server.URL) || loc.Query().Get("prompt") != c.want || loc.Query().Get("max_age") != c.maxAge {
			t.Errorf("%s: went to %s, want the provider with prompt %q, max_age %q", c.name, loc, c.want, c.maxAge)
		}
	}
}
