package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/cryptoops"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC ID part C step 2: loomcycle as an OpenID Connect provider.

const (
	rpRedirect = "https://rp.example/oidc/callback"
	rpIssuer   = "https://lc.example"
	rpNonce    = "n-0S6_WzA2Mj"
)

// withOIDC makes the fixture an OpenID Connect provider (a public URL and a
// sealer) and adds a public OIDC client "rp", changed by mut.
func (f *appFixture) withOIDC(t *testing.T, mut ...func(*config.AuthClientConfig)) {
	t.Helper()
	sealer, err := credential.NewSealer(testSecretKey, "")
	if err != nil {
		t.Fatal(err)
	}
	f.s.SetOIDCKeySealer(sealer)
	f.s.cfg().Env.PublicURL = rpIssuer + "/"
	f.setRP(t, mut...)
}

// setRP replaces the "rp" client with one built from mut.
func (f *appFixture) setRP(t *testing.T, mut ...func(*config.AuthClientConfig)) {
	t.Helper()
	cc := config.AuthClientConfig{Kind: "public", OIDC: true, RedirectURIs: []string{rpRedirect}}
	for _, m := range mut {
		m(&cc)
	}
	cl, err := config.ResolveAppClient("test", "rp", cc)
	if err != nil {
		t.Fatal(err)
	}
	clients := slices.DeleteFunc(f.s.cfg().ResolvedAuth.Clients, func(c config.AppClient) bool { return c.ID == "rp" })
	f.s.cfg().ResolvedAuth.Clients = append(clients, cl)
}

// rpAuthorize runs an authorize for "rp" with PKCE, scope and nonce.
func (f *appFixture) rpAuthorize(t *testing.T, scope string) *httptest.ResponseRecorder {
	t.Helper()
	q := url.Values{"response_type": {"code"}, "client_id": {"rp"}, "redirect_uri": {rpRedirect}, "state": {"s"},
		"code_challenge": {pkceChallenge(appTestVerifier)}, "code_challenge_method": {"S256"},
		"scope": {scope}, "nonce": {rpNonce}}
	return f.authorize(t, q, true)
}

// rpSignIn runs the whole flow for "rp" with scope and returns the token
// response.
func (f *appFixture) rpSignIn(t *testing.T, scope string) map[string]any {
	t.Helper()
	rec := f.rpAuthorize(t, scope)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("no code: %d %s %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	trec, body := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {rpRedirect}, "client_id": {"rp"}, "code_verifier": {appTestVerifier}})
	if trec.Code != http.StatusOK {
		t.Fatalf("exchange = %d %v", trec.Code, body)
	}
	return body
}

// get calls a GET handler with an optional bearer.
func (f *appFixture) get(t *testing.T, h http.HandlerFunc, path, bearer string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h(rec, r)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec, body
}

// verifyAgainst checks tok's signature against the keys in jwks and returns
// its claims; ok is false when no key verifies it.
func verifyAgainst(t *testing.T, jwks map[string]any, tok string) (map[string]any, bool) {
	t.Helper()
	keys, _ := jwks["keys"].([]any)
	for _, k := range keys {
		b, _ := json.Marshal(k)
		kt, pub, err := cryptoops.ParsePublicKey(string(b))
		if err != nil || kt != cryptoops.ECDSAP256 {
			t.Fatalf("a JWKS key is not P-256: %s %v", b, err)
		}
		if payload, _, ok := cryptoops.VerifyJWS(cryptoops.ECDSAP256, nil, pub, tok); ok {
			var claims map[string]any
			if err := json.Unmarshal(payload, &claims); err != nil {
				t.Fatal(err)
			}
			return claims, true
		}
	}
	return nil, false
}

func (f *appFixture) jwks(t *testing.T) map[string]any {
	t.Helper()
	rec, body := f.get(t, f.s.handleOIDCJWKS(oidcES256()), "/v1/_oauth/jwks", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("jwks = %d %s", rec.Code, rec.Body.String())
	}
	return body
}

func TestOIDC_DiscoveryNamesTheEndpointsAndES256(t *testing.T) {
	f := newAppFixture(t, "tenant")
	// No signing key can be kept without LOOMCYCLE_SECRET_KEY: no discovery.
	f.s.cfg().Env.PublicURL = rpIssuer
	if rec, _ := f.get(t, f.s.handleOIDCDiscovery(oidcES256()), "/.well-known/openid-configuration", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("discovery with no sealer = %d, want 404", rec.Code)
	}
	f.withOIDC(t)
	rec, d := f.get(t, f.s.handleOIDCDiscovery(oidcES256()), "/.well-known/openid-configuration", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("discovery = %d %s", rec.Code, rec.Body.String())
	}
	for k, want := range map[string]string{
		"issuer":                 rpIssuer,
		"authorization_endpoint": rpIssuer + "/v1/_oauth/authorize",
		"token_endpoint":         rpIssuer + "/v1/_oauth/token",
		"userinfo_endpoint":      rpIssuer + "/v1/_oauth/userinfo",
		"jwks_uri":               rpIssuer + "/v1/_oauth/jwks",
	} {
		if d[k] != want {
			t.Errorf("%s = %v, want %s", k, d[k], want)
		}
	}
	has := func(k, v string) bool {
		l, _ := d[k].([]any)
		return slices.Contains(l, any(v))
	}
	if !has("id_token_signing_alg_values_supported", "ES256") || !has("scopes_supported", "openid") ||
		!has("subject_types_supported", "public") || !has("token_endpoint_auth_methods_supported", "client_secret_basic") ||
		has("response_types_supported", "id_token") || d["registration_endpoint"] != nil {
		t.Fatalf("discovery = %v", d)
	}
}

func TestOIDC_SignInGetsAnIDTokenAndAUserinfoOnlyToken(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	body := f.rpSignIn(t, "openid profile email")
	idt, _ := body["id_token"].(string)
	at, _ := body["access_token"].(string)
	if idt == "" || at == "" || body["refresh_token"] != nil {
		t.Fatalf("token response = %v, want an id_token, an access token and no refresh token", body)
	}
	claims, ok := verifyAgainst(t, f.jwks(t), idt)
	if !ok {
		t.Fatal("the id_token does not verify against the JWKS")
	}
	wantSub := oidcSubject("acme", "google:100")
	if claims["iss"] != rpIssuer || claims["aud"] != "rp" || claims["nonce"] != rpNonce || claims["sub"] != wantSub ||
		claims["loomcycle_tenant"] != "acme" || claims["email"] != "100@acme.example" || claims["email_verified"] != true {
		t.Fatalf("id_token claims = %v", claims)
	}
	if exp, _ := claims["exp"].(float64); exp <= float64(time.Now().Unix()) {
		t.Fatalf("exp = %v", claims["exp"])
	}
	if claims["groups"] != nil {
		t.Fatalf("groups for an unmarked client: %v", claims["groups"])
	}
	rec, ui := f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", at)
	if rec.Code != http.StatusOK || ui["sub"] != wantSub || ui["email"] != "100@acme.example" {
		t.Fatalf("userinfo = %d %v", rec.Code, ui)
	}
	// The access token is good for userinfo alone: never a loomcycle API
	// bearer.
	if code, _ := f.bearerMe(t, at); code != http.StatusUnauthorized {
		t.Fatalf("the userinfo token on /v1/_me = %d, want 401", code)
	}
}

func TestOIDC_AuthorizeRefusesAnOIDCClientWithoutTheOpenIDScope(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	for _, scope := range []string{"", "profile email"} {
		rec := f.rpAuthorize(t, scope)
		if e, _ := errorOf(t, rec); e != "invalid_scope" {
			t.Errorf("scope %q: %d %s, want invalid_scope", scope, rec.Code, rec.Header().Get("Location"))
		}
	}
	q := url.Values{"response_type": {"code"}, "client_id": {"rp"}, "redirect_uri": {rpRedirect}, "state": {"s"},
		"code_challenge": {pkceChallenge(appTestVerifier)}, "code_challenge_method": {"S256"},
		"scope": {"openid"}, "nonce": {strings.Repeat("n", oidcMaxNonceLen+1)}}
	if e, _ := errorOf(t, f.authorize(t, q, true)); e != "invalid_request" {
		t.Errorf("an over-long nonce: %q, want invalid_request", e)
	}
}

// With no LOOMCYCLE_SECRET_KEY no key can sign an id_token: an OIDC client's
// authorize is refused, never answered with a plain API token.
func TestOIDC_AuthorizeRefusesAnOIDCClientWhenNoKeyCanSign(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.s.cfg().Env.PublicURL = rpIssuer
	f.setRP(t)
	rec := f.rpAuthorize(t, "openid")
	if e, _ := errorOf(t, rec); e != "temporarily_unavailable" {
		t.Fatalf("authorize with no sealer = %d %s, want temporarily_unavailable", rec.Code, rec.Header().Get("Location"))
	}
}

func TestOIDC_ARefreshTokenOnlyWithOfflineAccessAndItNeverBecomesABearer(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	body := f.rpSignIn(t, "openid offline_access")
	rt, _ := body["refresh_token"].(string)
	if rt == "" {
		t.Fatalf("offline_access: no refresh token in %v", body)
	}
	rec, rbody := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"rp"}})
	if rec.Code != http.StatusOK || rbody["id_token"] == nil {
		t.Fatalf("refresh = %d %v", rec.Code, rbody)
	}
	at, _ := rbody["access_token"].(string)
	if code, _ := f.bearerMe(t, at); code != http.StatusUnauthorized {
		t.Fatalf("a refreshed OIDC access token on /v1/_me = %d, want 401", code)
	}
}

func TestOIDC_UserinfoRefusesAMissingForgedIDOrRevokedToken(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	body := f.rpSignIn(t, "openid")
	at, _ := body["access_token"].(string)
	idt, _ := body["id_token"].(string)
	parts := strings.Split(at, ".")
	forgedClaims, _ := json.Marshal(map[string]any{"sub": oidcSubject("acme", "admin")})
	forged := parts[0] + "." + base64.RawURLEncoding.EncodeToString(forgedClaims) + "." + parts[2]
	for name, tok := range map[string]string{"missing": "", "forged": forged, "an id_token": idt, "junk": "lcrt_x"} {
		rec, _ := f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", tok)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: = %d %q, want 401 with a Bearer challenge", name, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
	}
	// A token this server signed with every claim of an access token but
	// another audience (an id_token's, the client id) is not one.
	var claims map[string]any
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	claims["aud"] = "rp"
	wrongAud, err := f.s.oidcSign(context.Background(), oidcES256(), time.Now().UTC(), claims)
	if err != nil {
		t.Fatal(err)
	}
	if rec, _ := f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", wrongAud); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a signed token for another audience = %d, want 401", rec.Code)
	}
	// The app ends the sign-in by revoking the access token: userinfo stops.
	if rec, _ := f.post(t, "/v1/_oauth/revoke", url.Values{"token": {at}, "client_id": {"rp"}}); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d", rec.Code)
	}
	if rec, _ := f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", at); rec.Code != http.StatusUnauthorized {
		t.Fatalf("userinfo after revoke = %d, want 401", rec.Code)
	}
}

// A signing key rotates ahead of use and stays published past its last
// token, so an id_token verifies across a rotation.
func TestOIDC_AnIDTokenVerifiesAcrossAKeyRotation(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	ctx := context.Background()
	t0 := time.Now().UTC()
	jwksAt := func(at time.Time) map[string]any {
		keys, err := f.s.oidcPublishedJWKS(ctx, oidcES256(), at)
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"keys": keys}
	}
	sign := func(at time.Time) string {
		tok, err := f.s.oidcSign(ctx, oidcES256(), at, map[string]any{"iss": rpIssuer, "at": at.Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	kidOf := func(tok string) string {
		_, _, _, kid, ok := cryptoops.ParseJWS(cryptoops.ECDSAP256, tok)
		if !ok {
			t.Fatalf("not a JWS: %s", tok)
		}
		return kid
	}
	published := func(jwks map[string]any, kid string) bool {
		for _, k := range jwks["keys"].([]any) {
			if k.(map[string]any)["kid"] == kid {
				return true
			}
		}
		return false
	}
	first := sign(t0)
	// Past the rotation age, a new key is published but does not sign yet.
	rotate := t0.Add(oidcKeyRotateAfter + time.Hour)
	pre := jwksAt(rotate)
	if n := len(pre["keys"].([]any)); n != 2 {
		t.Fatalf("after the rotation age: %d keys published, want 2 (the old signer and the next)", n)
	}
	if kidOf(sign(rotate)) != kidOf(first) {
		t.Fatal("before the next key's activation the old key should still sign")
	}
	after := rotate.Add(oidcKeyPrepublish + time.Minute)
	second := sign(after)
	if kidOf(second) == kidOf(first) || !published(pre, kidOf(second)) {
		t.Fatal("the next key should sign only after it was published ahead of its activation")
	}
	for name, tok := range map[string]string{"old": first, "new": second} {
		if _, ok := verifyAgainst(t, jwksAt(after), tok); !ok {
			t.Fatalf("the %s key's token does not verify after the rotation", name)
		}
	}
	// Past the overlap the old key leaves the JWKS.
	if _, ok := verifyAgainst(t, jwksAt(after.Add(oidcKeyRetain+time.Hour)), first); ok {
		t.Fatal("the retired key is still published past its overlap")
	}
	// Each key's private half is stored sealed, never in the clear.
	keys, _ := f.st.OIDCSigningKeyList(ctx, store.OIDCAlgES256)
	for _, k := range keys {
		if !strings.Contains(k.PrivateSealed, `"ciphertext"`) || strings.Contains(k.PrivateSealed, "BEGIN") {
			t.Fatalf("key %s is not stored sealed: %s", k.KID, k.PrivateSealed)
		}
	}
}

// sub names the tenant and the subject together (RFC ID section 5c): one
// subject in two tenants is two people at the relying party.
func TestOIDC_SubjectIsUniqueAcrossTenantsAndStable(t *testing.T) {
	pairs := [][2]string{{"acme", "alice"}, {"beta", "alice"}, {"a", "b:c"}, {"a:b", "c"}, {"", "alice"}, {"acme", "al ice/é"}}
	seen := map[string]bool{}
	for _, p := range pairs {
		s := oidcSubject(p[0], p[1])
		if seen[s] {
			t.Fatalf("%q in %q encodes to %q, which another pair has", p[1], p[0], s)
		}
		seen[s] = true
		if s != oidcSubject(p[0], p[1]) || strings.ContainsFunc(s, func(r rune) bool { return r <= 0x20 || r > 0x7e }) {
			t.Fatalf("%q is not stable printable ASCII", s)
		}
	}
	if got := oidcSubject("acme", "alice@example.com"); got != "acme:alice@example.com" {
		t.Fatalf("a plain subject encodes to %q", got)
	}
}

func TestOIDC_EmailOnlyWithTheScopeAndFromATrustedGate(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t, func(cc *config.AuthClientConfig) { cc.OIDCEmailGates = []string{"entra"} })
	claims, _ := verifyAgainst(t, f.jwks(t), f.rpSignIn(t, "openid email")["id_token"].(string))
	if claims["email"] != nil || claims["email_verified"] != nil {
		t.Fatalf("an address from an untrusted gate: %v", claims)
	}
	f.setRP(t)
	claims, _ = verifyAgainst(t, f.jwks(t), f.rpSignIn(t, "openid")["id_token"].(string))
	if claims["email"] != nil {
		t.Fatalf("an address without the email scope: %v", claims)
	}
}

func TestOIDC_GroupsOnlyForAClientMarkedForThem(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := context.Background()
	if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: "builders"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: "builders", MemberKind: "user", MemberID: "google:100"}); err != nil {
		t.Fatal(err)
	}
	f.s.SetACLResolver(aclres.New(f.st, authz.ModeCompat, 0))
	f.withOIDC(t)
	claims, _ := verifyAgainst(t, f.jwks(t), f.rpSignIn(t, "openid")["id_token"].(string))
	if claims["groups"] != nil {
		t.Fatalf("groups for an unmarked client: %v", claims)
	}
	f.setRP(t, func(cc *config.AuthClientConfig) { cc.OIDCGroups = true })
	claims, _ = verifyAgainst(t, f.jwks(t), f.rpSignIn(t, "openid")["id_token"].(string))
	if g, _ := claims["groups"].([]any); !slices.Contains(g, any("builders")) {
		t.Fatalf("groups for a marked client = %v", claims["groups"])
	}
}

// A sign-in keeps the kind it was made under: an OIDC sign-in never mints
// an API bearer after its client stops being OIDC, and a plain sign-in is
// never refreshed by a client that became OIDC.
func TestOIDC_ASignInIsNotRefreshedAcrossAClientKindChange(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	rt, _ := f.rpSignIn(t, "openid offline_access")["refresh_token"].(string)
	f.setRP(t, func(cc *config.AuthClientConfig) { cc.OIDC = false })
	rec, body := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"rp"}})
	if rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("an OIDC sign-in refreshed by a plain client = %d %v, want invalid_grant", rec.Code, body)
	}
	// A plain sign-in through "board", then board becomes OIDC.
	_, plainRT := f.signIn(t)
	cl, err := config.ResolveAppClient("test", "board", config.AuthClientConfig{Kind: "public", OIDC: true,
		RedirectURIs: []string{appTestRedirect}})
	if err != nil {
		t.Fatal(err)
	}
	clients := slices.DeleteFunc(f.s.cfg().ResolvedAuth.Clients, func(c config.AppClient) bool { return c.ID == "board" })
	f.s.cfg().ResolvedAuth.Clients = append(clients, cl)
	if rec, body := f.refresh(t, plainRT); rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("a plain sign-in refreshed by an OIDC client = %d %v, want invalid_grant", rec.Code, body)
	}
}

// An app token a client held before it became an OIDC client stops
// authenticating: an OIDC client holds no loomcycle API bearer.
func TestOIDC_AnAPITokenStopsWhenItsClientBecomesOIDC(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	at, _ := f.signIn(t)
	if code, _ := f.bearerMe(t, at); code != http.StatusOK {
		t.Fatalf("the plain app token before = %d", code)
	}
	cl, err := config.ResolveAppClient("test", "board", config.AuthClientConfig{Kind: "public", OIDC: true,
		RedirectURIs: []string{appTestRedirect}})
	if err != nil {
		t.Fatal(err)
	}
	clients := slices.DeleteFunc(f.s.cfg().ResolvedAuth.Clients, func(c config.AppClient) bool { return c.ID == "board" })
	f.s.cfg().ResolvedAuth.Clients = append(clients, cl)
	if code, _ := f.bearerMe(t, at); code != http.StatusUnauthorized {
		t.Fatalf("the app token after its client became OIDC = %d, want 401", code)
	}
}

// Junk bearers from one address (a shared proxy) must not lock a relying
// party out of userinfo: only failed verifications count, before the
// signature check, against a limit far above the token endpoint's.
func TestOIDC_UserinfoJunkTokensDoNotLockOutAValidOne(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	at, _ := f.rpSignIn(t, "openid")["access_token"].(string)
	for i := 0; i <= oauthThrottleLimit; i++ {
		if rec, _ := f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", "x.y.z"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("junk token %d = %d, want 401", i, rec.Code)
		}
	}
	if rec, _ := f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", at); rec.Code != http.StatusOK {
		t.Fatalf("a valid token after %d junk ones = %d, want 200", oauthThrottleLimit+1, rec.Code)
	}
	for i := 0; i < oidcUserinfoFailLimit; i++ {
		f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", "x.y.z")
	}
	if rec, _ := f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", "x.y.z"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("past the failure limit = %d, want 429", rec.Code)
	}
}

// max_age and any prompt but login and select_account are refused, never
// silently ignored.
func TestOIDC_AuthorizeRefusesMaxAgeAndOtherPrompts(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	for _, c := range []struct{ param, value, want string }{
		{"prompt", "none", "login_required"},
		{"prompt", "consent", "invalid_request"},
		{"prompt", "login consent", "invalid_request"},
		{"max_age", "0", "invalid_request"},
		{"max_age", "3600", "invalid_request"},
	} {
		q := url.Values{"response_type": {"code"}, "client_id": {"rp"}, "redirect_uri": {rpRedirect}, "state": {"s"},
			"code_challenge": {pkceChallenge(appTestVerifier)}, "code_challenge_method": {"S256"},
			"scope": {"openid"}, c.param: {c.value}}
		rec := f.authorize(t, q, true)
		if e, _ := errorOf(t, rec); e != c.want || !strings.HasPrefix(rec.Header().Get("Location"), rpRedirect) {
			t.Errorf("%s=%s: %d %s, want %s at the redirect URI", c.param, c.value, rec.Code, rec.Header().Get("Location"), c.want)
		}
	}
	_, d := f.get(t, f.s.handleOIDCDiscovery(oidcES256()), "/.well-known/openid-configuration", "")
	if v, _ := d["prompt_values_supported"].([]any); !slices.Equal(v, []any{"login", "select_account"}) {
		t.Fatalf("prompt_values_supported = %v", d["prompt_values_supported"])
	}
	if l, _ := d["claims_supported"].([]any); slices.Contains(l, any("auth_time")) {
		t.Fatal("auth_time is not a claim this server makes")
	}
}

// A signing key sealed under a LOOMCYCLE_SECRET_KEY the server no longer
// has is replaced at once, rather than leaving OpenID Connect down until the
// next rotation.
func TestOIDC_AKeyThatCannotBeOpenedIsReplacedAtOnce(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.withOIDC(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := f.s.oidcSign(ctx, oidcES256(), now, map[string]any{"iss": rpIssuer}); err != nil {
		t.Fatal(err)
	}
	other, err := credential.NewSealer("AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=", "")
	if err != nil {
		t.Fatal(err)
	}
	f.s.SetOIDCKeySealer(other)
	tok, err := f.s.oidcSign(ctx, oidcES256(), now.Add(oidcKeyReplaceAfter+time.Minute), map[string]any{"iss": rpIssuer})
	if err != nil {
		t.Fatalf("signing after the secret key changed: %v, want a fresh key", err)
	}
	if _, ok := verifyAgainst(t, f.jwks(t), tok); !ok {
		t.Fatal("the fresh key's token does not verify against the JWKS")
	}
}

// A relying party sees a guest as an account of the tenant entered, another
// one than the person's own, and the sign-in stops with the membership.
func TestOIDC_AGuestIsAnAccountOfTheTenantEntered(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	f.withOIDC(t)
	for i := range f.s.cfg().ResolvedAuth.Clients {
		f.s.cfg().ResolvedAuth.Clients[i].GuestTenants = true
	}
	arec := f.authorize(t, url.Values{"response_type": {"code"}, "client_id": {"rp"}, "redirect_uri": {rpRedirect}, "state": {"s"},
		"code_challenge": {pkceChallenge(appTestVerifier)}, "code_challenge_method": {"S256"},
		"scope": {"openid offline_access"}, "nonce": {rpNonce}, "tenant": {"cust"}}, true)
	loc, _ := url.Parse(arec.Header().Get("Location"))
	rec, body := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")},
		"redirect_uri": {rpRedirect}, "client_id": {"rp"}, "code_verifier": {appTestVerifier}})
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange = %d %v", rec.Code, body)
	}
	claims, ok := verifyAgainst(t, f.jwks(t), body["id_token"].(string))
	if !ok || claims["sub"] != oidcSubject("cust", entryGuest) || claims["sub"] == oidcSubject("acme", "google:100") {
		t.Fatalf("id_token = %v %v", ok, claims)
	}
	if n := len(f.entered(t)); n != 2 {
		t.Errorf("%d guest_entered records, want 2", n)
	}
	at := body["access_token"].(string)
	if rec, ui := f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", at); rec.Code != http.StatusOK || ui["sub"] != claims["sub"] {
		t.Fatalf("userinfo = %d %v", rec.Code, ui)
	}
	if _, err := f.st.GuestEnd(context.Background(), "cust", entryGuest, "removed", time.Now()); err != nil {
		t.Fatal(err)
	}
	if rec, _ := f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", at); rec.Code != http.StatusUnauthorized {
		t.Errorf("userinfo after the end = %d, want 401", rec.Code)
	}
	if rec, b := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {body["refresh_token"].(string)},
		"client_id": {"rp"}}); b["error"] != "invalid_grant" {
		t.Errorf("refresh after the end = %d %v, want invalid_grant", rec.Code, b)
	}
}
