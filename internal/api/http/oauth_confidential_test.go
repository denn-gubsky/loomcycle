package http

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// RFC ID part C: confidential clients — a server-side app (a forge) that
// authenticates to the token and revoke endpoints with a client secret.

const (
	forgeRedirect = "https://forge.example/user/oauth2/loomcycle/callback"
	forgeSecret   = "forge-secret-0123456789abcdef0123456789"
)

func hexSHA256(v string) string {
	s := sha256.Sum256([]byte(v))
	return hex.EncodeToString(s[:])
}

// withForge adds a config confidential client "forge" holding forgeSecret.
func (f *appFixture) withForge(t *testing.T) {
	t.Helper()
	cl, err := config.ResolveAppClient("test", "forge", config.AuthClientConfig{Kind: "confidential", RedirectURIs: []string{forgeRedirect}})
	if err != nil {
		t.Fatal(err)
	}
	cl.SecretSHA256 = []string{hexSHA256(forgeSecret)}
	f.s.cfg().ResolvedAuth.Clients = append(f.s.cfg().ResolvedAuth.Clients, cl)
}

func basicAuth(id, secret string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(id)+":"+url.QueryEscape(secret)))
}

// forgeCode runs an authorize for client (no PKCE unless withPKCE) and
// returns the code.
func (f *appFixture) forgeCode(t *testing.T, client, redirect string, withPKCE bool, mut ...func(url.Values)) string {
	t.Helper()
	q := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirect}, "state": {"s"}}
	if withPKCE {
		q.Set("code_challenge", pkceChallenge(appTestVerifier))
		q.Set("code_challenge_method", "S256")
	}
	for _, m := range mut {
		m(q)
	}
	rec := f.authorize(t, q, true)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("no code for %s: %d %s %s", client, rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	return code
}

func forgeExchangeForm(code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {forgeRedirect}}
}

func TestOAuthConfidential_SecretBasicAndPostBothSignIn(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	// client_secret_basic, no PKCE.
	rec, body := f.post(t, "/v1/_oauth/token", forgeExchangeForm(f.forgeCode(t, "forge", forgeRedirect, false)),
		"Authorization", basicAuth("forge", forgeSecret))
	if rec.Code != http.StatusOK || body["access_token"] == nil {
		t.Fatalf("basic = %d %v", rec.Code, body)
	}
	// client_secret_post, with PKCE (still accepted).
	form := forgeExchangeForm(f.forgeCode(t, "forge", forgeRedirect, true))
	form.Set("client_id", "forge")
	form.Set("client_secret", forgeSecret)
	form.Set("code_verifier", appTestVerifier)
	if rec, body := f.post(t, "/v1/_oauth/token", form); rec.Code != http.StatusOK || body["access_token"] == nil {
		t.Fatalf("post = %d %v", rec.Code, body)
	}
}

func TestOAuthConfidential_AWrongOrMissingSecretIsInvalidClientAndLeavesTheCode(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	code := f.forgeCode(t, "forge", forgeRedirect, false)
	for name, tc := range map[string]struct {
		form url.Values
		hdr  []string
	}{
		"missing":      {form: url.Values{"client_id": {"forge"}}},
		"wrong post":   {form: url.Values{"client_id": {"forge"}, "client_secret": {forgeSecret + "x"}}},
		"wrong basic":  {hdr: []string{"Authorization", basicAuth("forge", "nope")}},
		"empty basic":  {hdr: []string{"Authorization", basicAuth("forge", "")}},
		"broken basic": {hdr: []string{"Authorization", "Basic !!!"}},
	} {
		form := forgeExchangeForm(code)
		for k, v := range tc.form {
			form[k] = v
		}
		rec, body := f.post(t, "/v1/_oauth/token", form, tc.hdr...)
		if rec.Code != http.StatusUnauthorized || body["error"] != "invalid_client" {
			t.Errorf("%s: = %d %v, want 401 invalid_client", name, rec.Code, body)
		}
	}
	if n := countEvents(f.sink, "oauth_client_auth_failed"); n == 0 {
		t.Error("no oauth_client_auth_failed audit record")
	}
	// None of the refusals consumed the code: the app with its secret still
	// redeems it.
	if rec, body := f.post(t, "/v1/_oauth/token", forgeExchangeForm(code), "Authorization", basicAuth("forge", forgeSecret)); rec.Code != http.StatusOK {
		t.Fatalf("the real exchange after refusals = %d %v", rec.Code, body)
	}
}

func TestOAuthConfidential_APublicClientPresentingASecretIsRefused(t *testing.T) {
	f := newAppFixture(t, "tenant")
	for name, mut := range map[string]func(url.Values, *[]string){
		"post": func(v url.Values, _ *[]string) { v.Set("client_secret", "anything") },
		"basic": func(v url.Values, h *[]string) {
			v.Del("client_id")
			*h = []string{"Authorization", basicAuth("board", "anything")}
		},
	} {
		form := url.Values{"grant_type": {"authorization_code"}, "code": {f.code(t)}, "redirect_uri": {appTestRedirect},
			"client_id": {"board"}, "code_verifier": {appTestVerifier}}
		var hdr []string
		mut(form, &hdr)
		rec, body := f.post(t, "/v1/_oauth/token", form, hdr...)
		if rec.Code != http.StatusUnauthorized || body["error"] != "invalid_client" {
			t.Errorf("%s: = %d %v, want 401 invalid_client", name, rec.Code, body)
		}
	}
}

func TestOAuthConfidential_TwoAuthMethodsOrTwoClientIDsAreRefused(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	code := f.forgeCode(t, "forge", forgeRedirect, false)
	both := forgeExchangeForm(code)
	both.Set("client_id", "forge")
	both.Set("client_secret", forgeSecret)
	if rec, body := f.post(t, "/v1/_oauth/token", both, "Authorization", basicAuth("forge", forgeSecret)); rec.Code != http.StatusBadRequest ||
		body["error"] != "invalid_request" {
		t.Errorf("basic and post together = %d %v", rec.Code, body)
	}
	other := forgeExchangeForm(code)
	other.Set("client_id", "board")
	if rec, body := f.post(t, "/v1/_oauth/token", other, "Authorization", basicAuth("forge", forgeSecret)); rec.Code != http.StatusBadRequest ||
		body["error"] != "invalid_request" {
		t.Errorf("basic for one client, client_id another = %d %v", rec.Code, body)
	}
}

// RFC 9700 §2.1.1: a code_verifier for a code that had no challenge is a
// PKCE downgrade, refused; and a code with a challenge still needs its
// verifier from a confidential client.
func TestOAuthConfidential_PKCEIsOptionalButNeverDowngraded(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	noPKCE := forgeExchangeForm(f.forgeCode(t, "forge", forgeRedirect, false))
	noPKCE.Set("code_verifier", appTestVerifier)
	if rec, body := f.post(t, "/v1/_oauth/token", noPKCE, "Authorization", basicAuth("forge", forgeSecret)); rec.Code != http.StatusBadRequest ||
		body["error"] != "invalid_grant" {
		t.Errorf("verifier without a challenge = %d %v", rec.Code, body)
	}
	withPKCE := forgeExchangeForm(f.forgeCode(t, "forge", forgeRedirect, true))
	if rec, body := f.post(t, "/v1/_oauth/token", withPKCE, "Authorization", basicAuth("forge", forgeSecret)); rec.Code != http.StatusBadRequest ||
		body["error"] != "invalid_grant" {
		t.Errorf("a challenged code without its verifier = %d %v", rec.Code, body)
	}
	// A public client still cannot leave PKCE out.
	q := appAuthorizeParams(func(v url.Values) { v.Del("code_challenge"); v.Del("code_challenge_method") })
	if e, _ := errorOf(t, f.authorize(t, q, true)); e != "invalid_request" {
		t.Errorf("public client without PKCE: error = %q", e)
	}
}

func TestOAuthConfidential_RevokeNeedsTheSecret(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	_, body := f.post(t, "/v1/_oauth/token", forgeExchangeForm(f.forgeCode(t, "forge", forgeRedirect, false)),
		"Authorization", basicAuth("forge", forgeSecret))
	rt := body["refresh_token"].(string)
	if rec, _ := f.post(t, "/v1/_oauth/revoke", url.Values{"token": {rt}, "client_id": {"forge"}}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoke without the secret = %d", rec.Code)
	}
	fam := lastEvent(t, f.sink, "oauth_token_issued").AuthRecordID
	if row, _ := f.st.OAuthFamilyGet(context.Background(), fam); !row.RevokedAt.IsZero() {
		t.Fatal("a revoke without the secret ended the sign-in")
	}
	if rec, _ := f.post(t, "/v1/_oauth/revoke", url.Values{"token": {rt}}, "Authorization", basicAuth("forge", forgeSecret)); rec.Code != http.StatusOK {
		t.Fatalf("revoke with the secret = %d", rec.Code)
	}
	if row, _ := f.st.OAuthFamilyGet(context.Background(), fam); row.RevokedAt.IsZero() {
		t.Fatal("the revoke with the secret did not end the sign-in")
	}
}

func TestOAuthMetadata_ListsTheClientAuthMethods(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.s.cfg().Env.PublicURL = "https://lc.example"
	rec := httptest.NewRecorder()
	f.s.handleOAuthMetadata(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	for _, k := range []string{"token_endpoint_auth_methods_supported", "revocation_endpoint_auth_methods_supported"} {
		var parts []string
		for _, v := range body[k].([]any) {
			parts = append(parts, v.(string))
		}
		if got := strings.Join(parts, ","); got != "none,client_secret_basic,client_secret_post" {
			t.Errorf("%s = %s", k, got)
		}
	}
}

// ---- ClientDef: a generated secret, shown once, rotated with an overlap ----

func forgeDefClient() map[string]any {
	return map[string]any{"kind": "confidential", "redirect_uris": []string{forgeRedirect}}
}

func TestClientDef_AConfidentialClientsSecretIsShownOnceAndStoredHashed(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := clientOperatorCtx("acme", "op-a")
	created := mustClientDef(t, f.s, ctx, map[string]any{"op": "create", "name": "acme-forge", "client": forgeDefClient()})
	secret, _ := created["client_secret"].(string)
	if len(secret) < 43 {
		t.Fatalf("create = %v, want a generated client_secret", created)
	}
	for _, in := range []map[string]any{{"op": "get", "name": "acme-forge"}, {"op": "list"}} {
		_, _, text := clientDefCall(t, f.s, ctx, in)
		if strings.Contains(text, secret) || strings.Contains(text, "client_secret\"") {
			t.Errorf("%v shows the secret: %s", in["op"], text)
		}
	}
	rows, err := f.st.ClientSecretsLive(context.Background(), "acme-forge", time.Now())
	if err != nil || len(rows) != 1 || rows[0].SecretHash != hexSHA256(secret) || rows[0].CreatedBy != "op-a" {
		t.Fatalf("stored = %+v, %v", rows, err)
	}
	for _, e := range f.sink.events {
		if strings.Contains(e.AuthReason+e.TargetName+e.AuthClient, secret) {
			t.Fatalf("an audit record carries the secret: %+v", e)
		}
	}
	const cb = forgeRedirect
	code := f.forgeCode(t, "acme-forge", cb, false)
	if rec, body := f.post(t, "/v1/_oauth/token", forgeExchangeForm(code), "Authorization", basicAuth("acme-forge", secret)); rec.Code != http.StatusOK {
		t.Fatalf("exchange with the generated secret = %d %v", rec.Code, body)
	}
}

func TestClientDef_RotateSecretKeepsTheOldOneOnlyForTheOverlap(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := clientOperatorCtx("acme", "op-a")
	old := mustClientDef(t, f.s, ctx, map[string]any{"op": "create", "name": "acme-forge", "client": forgeDefClient()})["client_secret"].(string)
	rot := mustClientDef(t, f.s, ctx, map[string]any{"op": "rotate_secret", "name": "acme-forge", "overlap": "1h"})
	fresh, _ := rot["client_secret"].(string)
	if fresh == "" || fresh == old || rot["previous_secret_expires_at"] == nil {
		t.Fatalf("rotate = %v", rot)
	}
	try := func(secret string) int {
		code := f.forgeCode(t, "acme-forge", forgeRedirect, false)
		rec, _ := f.post(t, "/v1/_oauth/token", forgeExchangeForm(code), "Authorization", basicAuth("acme-forge", secret))
		return rec.Code
	}
	if c := try(old); c != http.StatusOK {
		t.Fatalf("old secret in the overlap = %d", c)
	}
	if c := try(fresh); c != http.StatusOK {
		t.Fatalf("new secret = %d", c)
	}
	// End the overlap now, as an overlap of zero does.
	mustClientDef(t, f.s, ctx, map[string]any{"op": "rotate_secret", "name": "acme-forge", "overlap": "0s"})
	if c := try(fresh); c != http.StatusUnauthorized {
		t.Fatalf("a rotated-out secret after a zero overlap = %d", c)
	}
	for _, bad := range []string{"-1h", "31d", "soon"} {
		if ok, _, text := clientDefCall(t, f.s, ctx, map[string]any{"op": "rotate_secret", "name": "acme-forge", "overlap": bad}); ok {
			t.Errorf("overlap %q accepted: %s", bad, text)
		}
	}
	if n := countEvents(f.sink, "client_def_secret_rotated"); n != 2 {
		t.Errorf("rotation audit records = %d, want 2", n)
	}
}

func TestClientDef_RotateSecretIsConfinedLikeEveryOtherWrite(t *testing.T) {
	f := newAppFixture(t, "tenant")
	mustClientDef(t, f.s, clientOperatorCtx("acme", "op-a"), map[string]any{"op": "create", "name": "acme-forge", "client": forgeDefClient()})
	mustClientDef(t, f.s, clientOperatorCtx("acme", "op-a"), map[string]any{"op": "create", "name": "acme-board", "client": boardClient()})
	for name, tc := range map[string]struct {
		ctx  context.Context
		in   map[string]any
		want string
	}{
		"other tenant": {clientOperatorCtx("globex", "op-g"), map[string]any{"op": "rotate_secret", "name": "acme-forge"}, "not found"},
		"config":       {clientAdminCtx(), map[string]any{"op": "rotate_secret", "name": "board"}, "config"},
		"public":       {clientOperatorCtx("acme", "op-a"), map[string]any{"op": "rotate_secret", "name": "acme-board"}, "public"},
	} {
		ok, _, text := clientDefCall(t, f.s, tc.ctx, tc.in)
		if ok || !strings.Contains(text, tc.want) {
			t.Errorf("%s: ok=%v %s, want a refusal with %q", name, ok, text, tc.want)
		}
	}
}

// Retiring a confidential client, or changing it to public, ends its secrets.
func TestClientDef_RetireOrPublicEndsTheSecrets(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := clientOperatorCtx("acme", "op-a")
	mustClientDef(t, f.s, ctx, map[string]any{"op": "create", "name": "f1", "client": forgeDefClient()})
	mustClientDef(t, f.s, ctx, map[string]any{"op": "retire", "name": "f1"})
	if rows, _ := f.st.ClientSecretsLive(context.Background(), "f1", time.Now()); len(rows) != 0 {
		t.Fatalf("secrets after retire = %+v", rows)
	}
	mustClientDef(t, f.s, ctx, map[string]any{"op": "create", "name": "f2", "client": forgeDefClient()})
	pub := forgeDefClient()
	pub["kind"] = "public"
	upd := mustClientDef(t, f.s, ctx, map[string]any{"op": "update", "name": "f2", "client": pub})
	if upd["client_secret"] != nil {
		t.Fatalf("update to public returned a secret: %v", upd)
	}
	if rows, _ := f.st.ClientSecretsLive(context.Background(), "f2", time.Now()); len(rows) != 0 {
		t.Fatalf("secrets after going public = %+v", rows)
	}
	// Back to confidential: a fresh secret, shown once.
	back := mustClientDef(t, f.s, ctx, map[string]any{"op": "update", "name": "f2", "client": forgeDefClient()})
	if s, _ := back["client_secret"].(string); s == "" {
		t.Fatalf("update to confidential = %v, want a new secret", back)
	}
	// A plain update of a confidential client keeps its secret.
	again := mustClientDef(t, f.s, ctx, map[string]any{"op": "update", "name": "f2", "client": forgeDefClient()})
	if again["client_secret"] != nil {
		t.Fatalf("a plain update minted a secret: %v", again)
	}
}

// An update from confidential to public must not leave the sign-ins made
// while the client authenticated refreshable with no secret: the change
// ends them, as a retire does.
func TestClientDef_ConfidentialToPublicEndsTheSignInsIssuedWithASecret(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := clientOperatorCtx("acme", "op-a")
	secret := mustClientDef(t, f.s, ctx, map[string]any{"op": "create", "name": "acme-forge", "client": forgeDefClient()})["client_secret"].(string)
	rec, body := f.post(t, "/v1/_oauth/token", forgeExchangeForm(f.forgeCode(t, "acme-forge", forgeRedirect, false)),
		"Authorization", basicAuth("acme-forge", secret))
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange = %d %v", rec.Code, body)
	}
	rt, at := body["refresh_token"].(string), body["access_token"].(string)
	pub := forgeDefClient()
	pub["kind"] = "public"
	mustClientDef(t, f.s, ctx, map[string]any{"op": "update", "name": "acme-forge", "client": pub})
	if rec, body := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt},
		"client_id": {"acme-forge"}}); rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("refresh with no secret after going public = %d %v", rec.Code, body)
	}
	if c, _ := f.bearerMe(t, at); c != http.StatusUnauthorized {
		t.Fatalf("access token after going public = %d", c)
	}
}

// A config client edited from confidential to public (no ClientDef update
// to end its sign-ins) still cannot refresh what it issued with a secret:
// the sign-in records that it was made by a confidential client.
func TestOAuthConfidential_AConfigClientTurnedPublicCannotRefreshItsSecretSignIns(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withForge(t)
	_, body := f.post(t, "/v1/_oauth/token", forgeExchangeForm(f.forgeCode(t, "forge", forgeRedirect, false)),
		"Authorization", basicAuth("forge", forgeSecret))
	rt, _ := body["refresh_token"].(string)
	if rt == "" {
		t.Fatalf("exchange = %v", body)
	}
	clients := f.s.cfg().ResolvedAuth.Clients
	for i := range clients {
		if clients[i].ID == "forge" {
			clients[i].Confidential, clients[i].SecretSHA256 = false, nil
		}
	}
	rec, body := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"forge"}})
	if rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("refresh after the config turned public = %d %v", rec.Code, body)
	}
	if e := lastEvent(t, f.sink, "oauth_token_refused"); e.AuthReason != "client_kind" {
		t.Fatalf("refusal reason = %q", e.AuthReason)
	}
}
