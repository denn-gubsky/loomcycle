package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/credential"
)

// fakeCallbacker answers the callback route as the manager would.
type fakeCallbacker struct {
	res   credential.OAuthCallbackResult
	err   error
	calls int
	got   [3]string
	by    credential.OAuthCallbackPerson
}

func (f *fakeCallbacker) ConnectCallback(_ context.Context, state, code, asError string, by credential.OAuthCallbackPerson) (credential.OAuthCallbackResult, error) {
	f.calls++
	f.got = [3]string{state, code, asError}
	f.by = by
	return f.res, f.err
}

// callbackServer is a server with sign-in configured: an open-mode server
// refuses every form POST (openmode_guard.go), and a code flow cannot start
// there anyway (no principal to bind it to).
func callbackServer(t *testing.T, cb oauthCredentialCallbacker) *Server {
	t.Helper()
	srv := newAppFixture(t, "tenant").s
	if cb != nil {
		srv.SetOAuthCredentialCallback(cb)
	}
	return srv
}

// postCallback is the confirmation page's form submission.
func postCallback(form url.Values) *http.Request {
	r := newLocalRequest("POST", credential.OAuthCallbackPath, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

// A cross-site form POST carrying the starter's session (a browser that
// sends a Strict cookie on one, or a lax-cookie deployment) is refused
// before the manager: nothing stored, the state not spent.
func TestOAuthCredentialCallback_CrossOriginPostIsRefusedBeforeTheManager(t *testing.T) {
	f := newAppFixture(t, "tenant")
	cb := &fakeCallbacker{res: credential.OAuthCallbackResult{Scope: "tenant"}}
	f.s.SetOAuthCredentialCallback(cb)
	for name, hdr := range map[string][2]string{
		"cross-site fetch": {"Sec-Fetch-Site", "cross-site"},
		"same-site fetch":  {"Sec-Fetch-Site", "same-site"},
		"other origin":     {"Origin", "https://evil.example"},
		"no origin at all": {"", ""},
		"opaque origin":    {"Origin", "null"},
	} {
		r := newLocalRequest("POST", credential.OAuthCallbackPath, strings.NewReader(url.Values{"state": {"st-1"}, "code": {"c"}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if hdr[0] != "" {
			r.Header.Set(hdr[0], hdr[1])
		}
		r.Header.Set("User-Agent", testUA)
		r.AddCookie(f.cookie)
		rec := httptest.NewRecorder()
		f.s.Mux().ServeHTTP(rec, r)
		if rec.Code != 403 || cb.calls != 0 {
			t.Errorf("%s: status %d, manager called %d times; want 403 and none", name, rec.Code, cb.calls)
		}
		assertCallbackHeaders(t, rec)
	}
}

// The authorization server's redirect is a cross-site navigation, which
// carries no SameSite=Strict session cookie: the GET only shows a
// confirmation page whose same-site POST does carry it. The GET itself
// never reaches the manager, so it can store no grant.
func TestOAuthCredentialCallback_RedirectOnlyShowsAConfirmationForm(t *testing.T) {
	cb := &fakeCallbacker{res: credential.OAuthCallbackResult{Scope: "tenant"}}
	rec := httptest.NewRecorder()
	callbackServer(t, cb).Mux().ServeHTTP(rec, newLocalRequest("GET", credential.OAuthCallbackPath+"?code=c%22%3E1&state=st-1", nil))
	if cb.calls != 0 {
		t.Fatalf("the redirect reached the manager %d times", cb.calls)
	}
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `method="post"`) || !strings.Contains(body, `action="`+credential.OAuthCallbackPath+`"`) {
		t.Errorf("status %d, body %s; want a POST form to the callback", rec.Code, body)
	}
	if !strings.Contains(body, `value="st-1"`) || !strings.Contains(body, `value="c&#34;&gt;1"`) {
		t.Errorf("the form does not carry the escaped state and code: %s", body)
	}
	assertCallbackHeaders(t, rec)
}

// The POST completes the connect as the browser's signed-in Web UI session:
// the manager is told who that is, and checks it is who started it.
func TestOAuthCredentialCallback_PostPassesTheSessionsPrincipal(t *testing.T) {
	f := newAppFixture(t, "tenant")
	cb := &fakeCallbacker{res: credential.OAuthCallbackResult{Scope: "user"}}
	f.s.SetOAuthCredentialCallback(cb)
	form := url.Values{"state": {"st-1"}, "code": {"code-1"}}
	r := postCallback(form)
	r.Header.Set("User-Agent", testUA)
	r.AddCookie(f.cookie)
	rec := httptest.NewRecorder()
	f.s.Mux().ServeHTTP(rec, r)
	if rec.Code != 303 || rec.Header().Get("Location") != "/ui/my-credentials" {
		t.Errorf("%d → %q, want 303 → /ui/my-credentials (%s)", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if cb.got != [3]string{"st-1", "code-1", ""} || cb.by != (credential.OAuthCallbackPerson{Tenant: "acme", Subject: "google:100"}) {
		t.Errorf("manager got %v as %+v", cb.got, cb.by)
	}
	assertCallbackHeaders(t, rec)

	// No session cookie: the manager is told there is no one (and refuses).
	cb2 := &fakeCallbacker{err: &credential.OAuthCallbackError{Reason: credential.OAuthRefusedSession}}
	f.s.SetOAuthCredentialCallback(cb2)
	rec = httptest.NewRecorder()
	f.s.Mux().ServeHTTP(rec, postCallback(form))
	if cb2.calls != 1 || cb2.by != (credential.OAuthCallbackPerson{}) || rec.Code != 403 {
		t.Errorf("without a session: calls %d as %+v, status %d; want one call as nobody, 403", cb2.calls, cb2.by, rec.Code)
	}
}

func TestOAuthCredentialCallback_SuccessSendsTheBrowserToItsCredentialsPage(t *testing.T) {
	for scope, page := range map[string]string{"user": "/ui/my-credentials", "tenant": "/ui/credentials"} {
		cb := &fakeCallbacker{res: credential.OAuthCallbackResult{Scope: scope}}
		rec := httptest.NewRecorder()
		callbackServer(t, cb).Mux().ServeHTTP(rec, postCallback(url.Values{"code": {"code-1"}, "state": {"st-1"}}))
		if rec.Code != 303 || rec.Header().Get("Location") != page {
			t.Errorf("%s: %d → %q, want 303 → %s", scope, rec.Code, rec.Header().Get("Location"), page)
		}
		if cb.got != [3]string{"st-1", "code-1", ""} {
			t.Errorf("%s: manager got %v", scope, cb.got)
		}
		assertCallbackHeaders(t, rec)
	}
}

func TestOAuthCredentialCallback_RefusalShowsAPageWithoutTheCodeOrState(t *testing.T) {
	for reason, status := range map[string]int{
		credential.OAuthRefusedStateUnknown:  400,
		credential.OAuthRefusedStateExpired:  400,
		credential.OAuthRefusedAuthorization: 400,
		credential.OAuthRefusedSession:       403,
		credential.OAuthRefusedExchange:      502,
	} {
		cb := &fakeCallbacker{err: &credential.OAuthCallbackError{Reason: reason}}
		rec := httptest.NewRecorder()
		callbackServer(t, cb).Mux().ServeHTTP(rec, postCallback(url.Values{"code": {"code-SECRET"}, "state": {"state-SECRET"}}))
		if rec.Code != status {
			t.Errorf("%s: status %d, want %d", reason, rec.Code, status)
		}
		if body := rec.Body.String(); strings.Contains(body, "SECRET") || !strings.Contains(body, "<html") {
			t.Errorf("%s: body echoes the request or is not a page: %s", reason, body)
		}
		assertCallbackHeaders(t, rec)
	}
}

func TestOAuthCredentialCallback_RepeatedParameterIsRefusedBeforeTheManager(t *testing.T) {
	cb := &fakeCallbacker{}
	srv := callbackServer(t, cb)
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, newLocalRequest("GET", credential.OAuthCallbackPath+"?code=a&state=s1&state=s2", nil))
	if rec.Code != 400 {
		t.Errorf("GET status %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, postCallback(url.Values{"code": {"a"}, "state": {"s1", "s2"}}))
	if rec.Code != 400 || cb.calls != 0 {
		t.Errorf("POST status %d, manager called %d times; want 400 and none", rec.Code, cb.calls)
	}
}

func TestOAuthCredentialCallback_WithoutAManagerAnswersNotFound(t *testing.T) {
	for _, r := range []*http.Request{
		newLocalRequest("GET", credential.OAuthCallbackPath+"?code=a&state=s", nil),
		postCallback(url.Values{"code": {"a"}, "state": {"s"}}),
	} {
		rec := httptest.NewRecorder()
		callbackServer(t, nil).Mux().ServeHTTP(rec, r)
		if rec.Code != 404 {
			t.Errorf("%s: status %d, want 404", r.Method, rec.Code)
		}
		assertCallbackHeaders(t, rec)
	}
}

func assertCallbackHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	h := rec.Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers Cache-Control %q, Referrer-Policy %q; want no-store, no-referrer", h.Get("Cache-Control"), h.Get("Referrer-Policy"))
	}
}

// RFC IM: a static OAuth client's secret is masked out of a persisted
// CredentialDef tool call like a value is; the rest of the oauth object
// stays readable.
func TestMaskCredentialCreateValue_OAuthClientSecret(t *testing.T) {
	in := json.RawMessage(`{"op":"create","usage":"oauth","name":"gdocs","oauth":{"resource":"https://docs.example.test/mcp",` +
		`"client":{"registration":"static","client_id":"cid-1","client_secret":"GOCSPX-leak"}}}`)
	out := maskCredentialCreateValue("CredentialDef", in)
	if strings.Contains(string(out), "GOCSPX-leak") {
		t.Errorf("the client secret survived masking: %s", out)
	}
	if !strings.Contains(string(out), "cid-1") || !strings.Contains(string(out), "docs.example.test") {
		t.Errorf("masking dropped the non-secret oauth fields: %s", out)
	}
	plain := json.RawMessage(`{"op":"create","usage":"oauth","name":"d","oauth":{"resource":"https://docs.example.test/mcp"}}`)
	if got := maskCredentialCreateValue("CredentialDef", plain); string(got) != string(plain) {
		t.Errorf("an oauth create without a secret was changed: %s", got)
	}
	bad := json.RawMessage(`{"op":"create","oauth":{"client":"GOCSPX-leak2"}}`)
	if got := maskCredentialCreateValue("CredentialDef", bad); strings.Contains(string(got), "GOCSPX-leak2") {
		t.Errorf("a malformed oauth.client was not blanked: %s", got)
	}
}

// encoding/json matches field names case-insensitively (with Unicode simple
// folding), so the tool takes {"OAuth":{"Client":{"Client_Secret":…}}} or
// {"VALUE":…} as its secret: the mask must blank every spelling it takes.
func TestMaskCredentialCreateValue_MasksEveryCaseSpellingTheToolDecodes(t *testing.T) {
	for _, in := range []string{
		`{"op":"create","OAuth":{"Client":{"Client_Secret":"leak-A"}}}`,
		`{"op":"create","OAUTH":{"CLIENT":{"CLIENT_SECRET":"leak-A"}}}`,
		`{"op":"create","oauth":{"client":{"client_ſecret":"leak-A"}}}`,
		`{"op":"create","Value":"leak-A"}`,
		`{"op":"create","PASSPHRASE":"leak-A","Blob":"leak-A"}`,
		`{"op":"create","value":"x","VALUE":"leak-A"}`,
	} {
		if out := maskCredentialCreateValue("CredentialDef", json.RawMessage(in)); strings.Contains(string(out), "leak-A") {
			t.Errorf("%s: a secret survived masking: %s", in, out)
		}
	}
	// The tool really decodes these spellings into its secret fields.
	var probe struct {
		OAuth struct {
			Client struct {
				ClientSecret string `json:"client_secret"`
			} `json:"client"`
		} `json:"oauth"`
	}
	if err := json.Unmarshal([]byte(`{"OAuth":{"Client":{"Client_Secret":"s"}}}`), &probe); err != nil || probe.OAuth.Client.ClientSecret != "s" {
		t.Fatalf("encoding/json did not fold the field names: %v %+v", err, probe)
	}
	if out := maskCredentialCreateValue("Crypto", json.RawMessage(`{"op":"encrypt","PLAINTEXT":"leak-A"}`)); strings.Contains(string(out), "leak-A") {
		t.Errorf("Crypto: a secret survived masking: %s", out)
	}
}
