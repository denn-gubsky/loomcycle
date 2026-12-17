package http

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/credential"
)

// fakeCallbacker answers the callback route as the manager would.
type fakeCallbacker struct {
	res   credential.OAuthCallbackResult
	err   error
	calls int
	got   [3]string
}

func (f *fakeCallbacker) ConnectCallback(_ context.Context, state, code, asError string) (credential.OAuthCallbackResult, error) {
	f.calls++
	f.got = [3]string{state, code, asError}
	return f.res, f.err
}

func callbackServer(t *testing.T, cb oauthCredentialCallbacker) *Server {
	t.Helper()
	srv := New(makeBaseConfig(), &stubResolver{}, nil, concurrency.New(8, 8, 5*time.Second), nil)
	if cb != nil {
		srv.SetOAuthCredentialCallback(cb)
	}
	return srv
}

func TestOAuthCredentialCallback_SuccessSendsTheBrowserToItsCredentialsPage(t *testing.T) {
	for scope, page := range map[string]string{"user": "/ui/my-credentials", "tenant": "/ui/credentials"} {
		cb := &fakeCallbacker{res: credential.OAuthCallbackResult{Scope: scope}}
		rec := httptest.NewRecorder()
		callbackServer(t, cb).Mux().ServeHTTP(rec, newLocalRequest("GET", credential.OAuthCallbackPath+"?code=code-1&state=st-1", nil))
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
		credential.OAuthRefusedExchange:      502,
	} {
		cb := &fakeCallbacker{err: &credential.OAuthCallbackError{Reason: reason}}
		rec := httptest.NewRecorder()
		callbackServer(t, cb).Mux().ServeHTTP(rec, newLocalRequest("GET", credential.OAuthCallbackPath+"?code=code-SECRET&state=state-SECRET", nil))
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
	rec := httptest.NewRecorder()
	callbackServer(t, cb).Mux().ServeHTTP(rec, newLocalRequest("GET", credential.OAuthCallbackPath+"?code=a&state=s1&state=s2", nil))
	if rec.Code != 400 || cb.calls != 0 {
		t.Errorf("status %d, manager called %d times; want 400 and none", rec.Code, cb.calls)
	}
}

func TestOAuthCredentialCallback_WithoutAManagerAnswersNotFound(t *testing.T) {
	rec := httptest.NewRecorder()
	callbackServer(t, nil).Mux().ServeHTTP(rec, newLocalRequest("GET", credential.OAuthCallbackPath+"?code=a&state=s", nil))
	if rec.Code != 404 {
		t.Errorf("status %d, want 404", rec.Code)
	}
	assertCallbackHeaders(t, rec)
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
