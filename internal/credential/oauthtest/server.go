// Package oauthtest is an invented OAuth authorization server and protected
// resource for tests of OAuth credentials (RFC GB): protected resource
// metadata, authorization server metadata, dynamic registration that refuses
// a device-only client, the device grant, the authorization code grant with
// PKCE for a client registered by hand (RFC IM), a token endpoint that
// rotates the refresh token on every refresh, revocation and userinfo. It
// names no real service. Tests only.
package oauthtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// How the token endpoint signs the OpenID Connect id_token it adds to a
// grant (Server.IDToken).
const (
	// IDTokenSigned signs with the key the server publishes at its jwks_uri.
	IDTokenSigned = "signed"
	// IDTokenWrongKey signs with another key under the published key's kid.
	IDTokenWrongKey = "wrong-key"
	// IDTokenAlgNone sends an unsigned token (alg none).
	IDTokenAlgNone = "alg-none"
	// IDTokenHS256 signs with HMAC-SHA256 keyed by the client_id, a value
	// the client knows: the algorithm-confusion forgery.
	IDTokenHS256 = "hs256"
)

// idTokenKid is the kid of the key the server publishes.
const idTokenKid = "fake-k1"

// The grant types the server knows.
const (
	grantDeviceCode   = "urn:ietf:params:oauth:grant-type:device_code"
	grantRefreshToken = "refresh_token"
	grantAuthCode     = "authorization_code"
)

// Server is an invented OAuth authorization server and protected resource
// on one TLS test server: protected resource metadata, authorization server
// metadata, dynamic registration that refuses a device-only client, the
// device grant, a token endpoint that rotates the refresh token on every
// refresh (optionally adding an OpenID Connect id_token), revocation,
// userinfo and a JWKS. Knobs make it misbehave; counters say
// what was called.
type Server struct {
	t   *testing.T
	Srv *httptest.Server

	mu sync.Mutex // guards every field below
	// knobs
	ApproveAfter    int  // device polls answered authorization_pending first
	SlowDowns       int  // then this many slow_down
	DenyDevice      bool // access_denied instead of a grant
	AccessTTL       int64
	GrantOpenID     bool
	Fail5xx         int  // token requests answered 500 (body echoes the refresh token)
	InvalidClient   int  // device requests answered invalid_client
	Revoke500       bool // revocation answers 500
	TokenDelay      time.Duration
	RequireResource bool
	MetaOverride    func(map[string]any)
	Interval        int // the device poll interval it names (default 5)
	// NoDeviceGrant is a server without the device grant: its metadata
	// names no device endpoint and it registers no client asking for it.
	NoDeviceGrant bool
	// IssueClientSecret answers a registration with a client_secret too (it
	// is not checked at the token endpoint).
	IssueClientSecret bool
	// Resource serves the protected resource itself (at Resource()); nil
	// answers 404.
	ResourceHandler http.Handler
	// IDToken adds an id_token to every grant, made as the IDToken*
	// constant says; "" adds none.
	IDToken string
	// IDTokenClaims edits the claims before signing. The defaults: iss the
	// server, aud the client_id, sub u-1, email idtoken@example.test with
	// email_verified true, preferred_username idtoken-user, iat now, exp an
	// hour on.
	IDTokenClaims func(c map[string]any)
	// IDTokenKid overrides the kid in the token's header.
	IDTokenKid string
	// Now is the clock the claims are stamped from (nil: time.Now).
	Now func() time.Time
	// PRMOverride edits the protected resource metadata before it is sent.
	PRMOverride func(map[string]any)

	// state
	clients       map[string]bool
	devices       map[string]*fakeDevice
	refresh       map[string]bool // live refresh tokens
	access        map[string]bool
	Revoked       []string
	IssuedAccess  []string
	IssuedRefresh []string
	IssuedDevice  []string
	DevicePolls   int
	Registrations []map[string]any
	TokenForms    []map[string][]string

	// IssuedClientSecrets: with IssueClientSecret, one per registration.
	IssuedClientSecrets []string
	IssuedIDTokens      []string
	// static clients registered by hand (AddStaticClient): id → secret
	// ("" for a public client).
	staticSecrets map[string]string
	// registered clients' redirect URIs (register): id → the one URI the
	// authorization endpoint redirects that client to.
	redirects   map[string]string
	codes       map[string]*fakeCode
	IssuedCodes []string
	// AuthorizeQueries are the authorization URLs' queries Approve saw.
	AuthorizeQueries []map[string][]string
	// Alt is a second server on another host (its own port) sharing every
	// route, for endpoints on another host than the issuer's.
	Alt *httptest.Server

	signKey, wrongKey *ecdsa.PrivateKey
	calls             map[string]*atomic.Int64
}

type fakeDevice struct {
	clientID string
	polls    int
}

type fakeCode struct {
	clientID, redirect, challenge string
}

// New starts a Server, closed when t ends.
func New(t *testing.T) *Server {
	t.Helper()
	f := &Server{t: t, AccessTTL: 300, RequireResource: true, Interval: 5,
		clients: map[string]bool{}, devices: map[string]*fakeDevice{}, refresh: map[string]bool{}, access: map[string]bool{},
		staticSecrets: map[string]string{}, codes: map[string]*fakeCode{}, redirects: map[string]string{},
		calls: map[string]*atomic.Int64{}}
	var err error
	if f.signKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	if f.wrongKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"prm", "meta", "register", "device", "token", "revoke", "userinfo", "jwks"} {
		f.calls[k] = &atomic.Int64{}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", f.prm)
	mux.HandleFunc("/.well-known/oauth-authorization-server", f.meta)
	mux.HandleFunc("/register", f.register)
	mux.HandleFunc("/device", f.device)
	mux.HandleFunc("/token", f.token)
	mux.HandleFunc("/revoke", f.revoke)
	mux.HandleFunc("/userinfo", f.userinfo)
	mux.HandleFunc("/jwks", f.jwks)
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		h := f.ResourceHandler
		f.mu.Unlock()
		if h == nil {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
	f.Srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.Srv.Close)
	// Every httptest TLS server presents the same test certificate, so the
	// client that trusts Srv trusts Alt.
	f.Alt = httptest.NewTLSServer(mux)
	t.Cleanup(f.Alt.Close)
	return f
}

// AddStaticClient registers a client by hand, as an owner does in a
// provider's console: id, and secret ("" for a public client), which the
// token endpoint then checks.
func (f *Server) AddStaticClient(id, secret string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clients[id] = true
	f.staticSecrets[id] = secret
}

// ForgetClients drops every client, as an authorization server does whose
// registrations expire: each is then an invalid_client.
func (f *Server) ForgetClients() {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.clients)
}

// Approve is the owner approving the authorization URL in a browser: it
// checks the code flow's parameters and returns the code the server would
// redirect back with.
func (f *Server) Approve(authURL string) (string, error) {
	u, err := url.Parse(authURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.AuthorizeQueries = append(f.AuthorizeQueries, q)
	switch {
	case q.Get("response_type") != "code":
		return "", errors.New("response_type is not code")
	case !f.clients[q.Get("client_id")]:
		return "", errors.New("unknown client_id")
	case q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "":
		return "", errors.New("no S256 code_challenge")
	case q.Get("redirect_uri") == "" || q.Get("state") == "":
		return "", errors.New("no redirect_uri or state")
	}
	// A registered client is redirected only to the URI it registered.
	if want, ok := f.redirects[q.Get("client_id")]; ok && want != q.Get("redirect_uri") {
		return "", errors.New("redirect_uri is not one the client registered")
	}
	code := randTok("code-")
	f.codes[code] = &fakeCode{clientID: q.Get("client_id"), redirect: q.Get("redirect_uri"), challenge: q.Get("code_challenge")}
	f.IssuedCodes = append(f.IssuedCodes, code)
	return code, nil
}

// clientAuthenticated checks a hand-registered confidential client's secret,
// sent by client_secret_post or client_secret_basic. Called under f.mu.
func (f *Server) clientAuthenticated(r *http.Request, id string) bool {
	want, static := f.staticSecrets[id]
	if !static || want == "" {
		return true
	}
	got := r.Form.Get("client_secret")
	if u, p, ok := r.BasicAuth(); ok {
		uid, _ := url.QueryUnescape(u)
		if uid != id {
			return false
		}
		got, _ = url.QueryUnescape(p)
	}
	return hmac.Equal([]byte(got), []byte(want))
}

// Resource is the protected resource's URL.
func (f *Server) Resource() string { return f.Srv.URL + "/mcp" }

// Count is how often endpoint k (prm, meta, register, device, token,
// revoke, userinfo, jwks) was called.
func (f *Server) Count(k string) int64 { return f.calls[k].Load() }

// Client is an HTTP client that trusts the test server and follows no
// redirect, as production's does.
func (f *Server) Client() *http.Client {
	c := f.Srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

func randTok(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// WriteJSON writes v as a JSON answer with status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *Server) prm(w http.ResponseWriter, r *http.Request) {
	f.calls["prm"].Add(1)
	m := map[string]any{"resource": f.Resource(), "authorization_servers": []string{f.Srv.URL}}
	f.mu.Lock()
	if f.PRMOverride != nil {
		f.PRMOverride(m)
	}
	f.mu.Unlock()
	WriteJSON(w, 200, m)
}

func (f *Server) meta(w http.ResponseWriter, r *http.Request) {
	f.calls["meta"].Add(1)
	m := map[string]any{
		"issuer":                        f.Srv.URL,
		"authorization_endpoint":        f.Srv.URL + "/authorize",
		"token_endpoint":                f.Srv.URL + "/token",
		"device_authorization_endpoint": f.Srv.URL + "/device",
		"registration_endpoint":         f.Srv.URL + "/register",
		"revocation_endpoint":           f.Srv.URL + "/revoke",
		"userinfo_endpoint":             f.Srv.URL + "/userinfo",
		"jwks_uri":                      f.Srv.URL + "/jwks",
	}
	f.mu.Lock()
	if f.NoDeviceGrant {
		delete(m, "device_authorization_endpoint")
	}
	if f.MetaOverride != nil {
		f.MetaOverride(m)
	}
	f.mu.Unlock()
	WriteJSON(w, 200, m)
}

// register refuses a client that asks for the device grant alone, as some
// authorization servers do: it must also be a code-grant client with one
// redirect, a loopback one (native) or an https one (the code flow's
// callback, RFC IM Q6).
func (f *Server) register(w http.ResponseWriter, r *http.Request) {
	f.calls["register"].Add(1)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Registrations = append(f.Registrations, body)
	grants, _ := body["grant_types"].([]any)
	has := func(g string) bool { return slices.Contains(grants, any(g)) }
	redirects, _ := body["redirect_uris"].([]any)
	redirect := ""
	if len(redirects) == 1 {
		redirect, _ = redirects[0].(string)
	}
	validRedirect := strings.HasPrefix(redirect, "http://127.0.0.1:") || strings.HasPrefix(redirect, "https://")
	if f.NoDeviceGrant && has(grantDeviceCode) {
		WriteJSON(w, 400, map[string]any{"error": "invalid_client_metadata", "error_description": "unsupported grant type"})
		return
	}
	if !has(grantAuthCode) || (!f.NoDeviceGrant && !has(grantDeviceCode)) || !has(grantRefreshToken) || !validRedirect {
		WriteJSON(w, 400, map[string]any{"error": "invalid_client_metadata", "error_description": "one loopback or https redirect is required"})
		return
	}
	id := randTok("client-")
	f.clients[id] = true
	f.redirects[id] = redirect
	answer := map[string]any{"client_id": id}
	if f.IssueClientSecret {
		secret := randTok("csecret-")
		f.IssuedClientSecrets = append(f.IssuedClientSecrets, secret)
		answer["client_secret"] = secret
	}
	WriteJSON(w, 201, answer)
}

func (f *Server) device(w http.ResponseWriter, r *http.Request) {
	f.calls["device"].Add(1)
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	clientID := r.Form.Get("client_id")
	if u, _, ok := r.BasicAuth(); ok {
		clientID, _ = url.QueryUnescape(u)
	}
	if f.InvalidClient > 0 || !f.clients[clientID] || !f.clientAuthenticated(r, clientID) {
		if f.InvalidClient > 0 {
			f.InvalidClient--
		}
		WriteJSON(w, 401, map[string]any{"error": "invalid_client"})
		return
	}
	code := randTok("devcode-")
	f.devices[code] = &fakeDevice{clientID: clientID}
	f.IssuedDevice = append(f.IssuedDevice, code)
	WriteJSON(w, 200, map[string]any{"device_code": code, "user_code": "ABCD-EFGH",
		"verification_uri": f.Srv.URL + "/verify", "verification_uri_complete": f.Srv.URL + "/verify?code=ABCD-EFGH",
		"expires_in": 299, "interval": f.Interval})
}

func (f *Server) issue(w http.ResponseWriter, clientID string) {
	at, rt := randTok("at-"), randTok("rt-")
	f.access[at], f.refresh[rt] = true, true
	f.IssuedAccess = append(f.IssuedAccess, at)
	f.IssuedRefresh = append(f.IssuedRefresh, rt)
	scope := "mcp"
	if f.GrantOpenID {
		scope = "openid mcp"
	}
	answer := map[string]any{"access_token": at, "refresh_token": rt, "token_type": "Bearer",
		"expires_in": f.AccessTTL, "scope": scope}
	if f.IDToken != "" {
		idt := f.idToken(clientID)
		f.IssuedIDTokens = append(f.IssuedIDTokens, idt)
		answer["id_token"] = idt
	}
	WriteJSON(w, 200, answer)
}

// idToken makes an id_token for clientID as f.IDToken says. Called under
// f.mu.
func (f *Server) idToken(clientID string) string {
	now := time.Now()
	if f.Now != nil {
		now = f.Now()
	}
	claims := map[string]any{"iss": f.Srv.URL, "aud": clientID, "sub": "u-1",
		"email": "idtoken@example.test", "email_verified": true, "preferred_username": "idtoken-user",
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	if f.IDTokenClaims != nil {
		f.IDTokenClaims(claims)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		f.t.Fatal(err)
	}
	kid := idTokenKid
	if f.IDTokenKid != "" {
		kid = f.IDTokenKid
	}
	b64 := base64.RawURLEncoding.EncodeToString
	switch f.IDToken {
	case IDTokenAlgNone:
		return b64([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + b64(payload) + "."
	case IDTokenHS256:
		input := b64([]byte(`{"alg":"HS256","typ":"JWT","kid":"`+kid+`"}`)) + "." + b64(payload)
		mac := hmac.New(sha256.New, []byte(clientID))
		mac.Write([]byte(input))
		return input + "." + b64(mac.Sum(nil))
	}
	key := f.signKey
	if f.IDToken == IDTokenWrongKey {
		key = f.wrongKey
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader(jose.HeaderKey("kid"), kid))
	if err != nil {
		f.t.Fatal(err)
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := jws.CompactSerialize()
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// jwks publishes the id_token signing key.
func (f *Server) jwks(w http.ResponseWriter, _ *http.Request) {
	f.calls["jwks"].Add(1)
	WriteJSON(w, 200, map[string]any{"keys": []jose.JSONWebKey{
		{Key: &f.signKey.PublicKey, KeyID: idTokenKid, Algorithm: string(jose.ES256), Use: "sig"}}})
}

func (f *Server) token(w http.ResponseWriter, r *http.Request) {
	f.calls["token"].Add(1)
	_ = r.ParseForm()
	f.mu.Lock()
	delay := f.TokenDelay
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.TokenForms = append(f.TokenForms, r.Form)
	clientID := r.Form.Get("client_id")
	if u, _, ok := r.BasicAuth(); ok {
		clientID, _ = url.QueryUnescape(u)
	}
	if !f.clients[clientID] || !f.clientAuthenticated(r, clientID) {
		WriteJSON(w, 401, map[string]any{"error": "invalid_client"})
		return
	}
	if f.RequireResource && r.Form.Get("resource") != f.Resource() {
		WriteJSON(w, 400, map[string]any{"error": "invalid_target"})
		return
	}
	switch r.Form.Get("grant_type") {
	case grantAuthCode:
		c := f.codes[r.Form.Get("code")]
		delete(f.codes, r.Form.Get("code")) // a code is spent by any attempt
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if c == nil || c.clientID != clientID || c.redirect != r.Form.Get("redirect_uri") ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge {
			WriteJSON(w, 400, map[string]any{"error": "invalid_grant"})
			return
		}
		f.issue(w, clientID)
	case grantDeviceCode:
		d := f.devices[r.Form.Get("device_code")]
		if d == nil {
			WriteJSON(w, 400, map[string]any{"error": "invalid_grant"})
			return
		}
		f.DevicePolls++
		d.polls++
		switch {
		case d.polls <= f.ApproveAfter:
			WriteJSON(w, 400, map[string]any{"error": "authorization_pending"})
		case d.polls <= f.ApproveAfter+f.SlowDowns:
			WriteJSON(w, 400, map[string]any{"error": "slow_down"})
		case f.DenyDevice:
			WriteJSON(w, 400, map[string]any{"error": "access_denied"})
		default:
			delete(f.devices, r.Form.Get("device_code"))
			f.issue(w, clientID)
		}
	case grantRefreshToken:
		rt := r.Form.Get("refresh_token")
		if f.Fail5xx > 0 {
			f.Fail5xx--
			// A body that echoes the token: it must never be quoted.
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(500)
			// #nosec G705 -- a test fake authorization server: the body deliberately echoes the refresh token so the no-leak test proves loomcycle never quotes a response body; plain text, never served outside tests
			_, _ = w.Write([]byte("internal error while handling " + rt))
			return
		}
		if !f.refresh[rt] {
			WriteJSON(w, 400, map[string]any{"error": "invalid_grant", "error_description": "refresh token " + rt + " is not valid"})
			return
		}
		delete(f.refresh, rt) // every refresh rotates the refresh token
		f.issue(w, clientID)
	default:
		WriteJSON(w, 400, map[string]any{"error": "unsupported_grant_type"})
	}
}

func (f *Server) revoke(w http.ResponseWriter, r *http.Request) {
	f.calls["revoke"].Add(1)
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Revoke500 {
		w.WriteHeader(500)
		return
	}
	tok := r.Form.Get("token")
	f.Revoked = append(f.Revoked, tok)
	delete(f.refresh, tok)
	w.WriteHeader(200)
}

func (f *Server) userinfo(w http.ResponseWriter, r *http.Request) {
	f.calls["userinfo"].Add(1)
	f.mu.Lock()
	ok := f.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	f.mu.Unlock()
	if !ok {
		WriteJSON(w, 401, map[string]any{"error": "invalid_token"})
		return
	}
	WriteJSON(w, 200, map[string]any{"sub": "u-1", "email": "someone@example.test"})
}

// Secrets returns every token, id_token, device code and client secret the
// server issued.
func (f *Server) Secrets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string{}, f.IssuedAccess...)
	out = append(out, f.IssuedRefresh...)
	out = append(out, f.IssuedDevice...)
	out = append(out, f.IssuedIDTokens...)
	out = append(out, f.IssuedCodes...)
	for _, s := range f.staticSecrets {
		if s != "" {
			out = append(out, s)
		}
	}
	return append(out, f.IssuedClientSecrets...)
}

// LastAccess is the access token issued last.
func (f *Server) LastAccess() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.IssuedAccess) == 0 {
		return ""
	}
	return f.IssuedAccess[len(f.IssuedAccess)-1]
}

// Set changes the server's knobs or reads its state under its lock.
func (f *Server) Set(fn func(f *Server)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}
