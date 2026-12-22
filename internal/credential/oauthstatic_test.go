package credential

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/credential/oauthtest"
)

// The static client (RFC IM) the tests register by hand at the fake.
const (
	testStaticClientID     = "static-client-1.apps.example.test"
	testStaticClientSecret = "csecret-static-0123456789"
	testPublicURL          = "https://loom.example.test"
)

func staticConfig(f *oauthtest.Server) OAuthConfig {
	return OAuthConfig{Resource: f.Resource(), Issuer: f.Srv.URL, Scopes: []string{"docs"},
		AuthorizeParams: map[string]string{"access_type": "offline", "prompt": "consent"},
		Client: OAuthClientConfig{Registration: OAuthRegistrationStatic, ClientID: testStaticClientID,
			TokenEndpointAuth: OAuthAuthClientSecretPost}}
}

// newStaticHarness is a harness whose fake knows the static client, whose
// token and authorization endpoints sit on another host than the issuer
// (as Google's do), and whose manager has a public URL.
func newStaticHarness(t *testing.T) *oauthHarness {
	t.Helper()
	h := newOAuthHarness(t)
	h.f.AddStaticClient(testStaticClientID, testStaticClientSecret)
	h.f.Set(func(f *oauthtest.Server) {
		alt := f.Alt.URL
		f.MetaOverride = func(m map[string]any) {
			m["token_endpoint"] = alt + "/token"
			m["authorization_endpoint"] = alt + "/authorize"
			delete(m, "registration_endpoint")
			delete(m, "device_authorization_endpoint")
		}
	})
	h.m.SetPublicURL(testPublicURL + "/")
	return h
}

func (h *oauthHarness) createStatic(t *testing.T, id Identity) {
	t.Helper()
	if _, err := h.e.PutOAuth(context.Background(), id, staticConfig(h.f), nil, testStaticClientSecret); err != nil {
		t.Fatal(err)
	}
}

// starterReq starts a connect as alice of tenant acme; alice is her Web UI
// session at the callback.
var (
	starterReq = OAuthConnectRequest{StartedTenant: "acme", StartedBy: "alice"}
	alice      = OAuthCallbackPerson{Tenant: "acme", Subject: "alice"}
)

// startCode creates (when absent) and starts a code flow for id, returning
// the authorization URL and the state in it.
func (h *oauthHarness) startCode(t *testing.T, id Identity) (string, string) {
	t.Helper()
	if _, err := h.e.Get(context.Background(), id); err != nil {
		h.createStatic(t, id)
	}
	start, err := h.m.ConnectStart(context.Background(), id, starterReq)
	if err != nil {
		t.Fatalf("ConnectStart: %v", err)
	}
	if start.Flow != OAuthFlowCode || start.AuthorizationURL == "" || start.ExpiresIn != 600 {
		t.Fatalf("start = %+v, want a code flow", start)
	}
	u, err := url.Parse(start.AuthorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	return start.AuthorizationURL, u.Query().Get("state")
}

func callbackReason(err error) string {
	var ce *OAuthCallbackError
	if errors.As(err, &ce) {
		return ce.Reason
	}
	return ""
}

// The config is hashed into the seal: a dynamic config must marshal exactly
// as it did before the static fields existed, or every stored OAuth
// credential stops opening.
func TestOAuthConfig_DynamicConfigMarshalsAsBeforeTheStaticFields(t *testing.T) {
	raw, err := json.Marshal(OAuthConfig{Resource: "https://docs.example.test/mcp", Scopes: []string{"a"},
		Client: OAuthClientConfig{Registration: OAuthRegistrationDynamic, TokenEndpointAuth: OAuthAuthNone}})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"resource":"https://docs.example.test/mcp","client":{"registration":"dynamic","token_endpoint_auth":"none"},"scopes":["a"]}`
	if string(raw) != want {
		t.Errorf("marshal = %s, want %s", raw, want)
	}
}

func TestPutOAuth_StaticClientValidation(t *testing.T) {
	e := newEngine(t, testKey(1))
	f := oauthtest.New(t)
	for name, tc := range map[string]struct {
		edit   func(*OAuthConfig)
		secret string
		ok     bool
	}{
		"confidential":           {func(*OAuthConfig) {}, testStaticClientSecret, true},
		"public":                 {func(c *OAuthConfig) { c.Client.TokenEndpointAuth = OAuthAuthNone }, "", true},
		"basic":                  {func(c *OAuthConfig) { c.Client.TokenEndpointAuth = OAuthAuthClientSecretBasic }, "s", true},
		"device flow":            {func(c *OAuthConfig) { c.Client.Flow = OAuthFlowDevice }, "s", true},
		"no issuer":              {func(c *OAuthConfig) { c.Issuer = "" }, "s", false},
		"no client id":           {func(c *OAuthConfig) { c.Client.ClientID = "" }, "s", false},
		"no secret":              {func(*OAuthConfig) {}, "", false},
		"secret on public":       {func(c *OAuthConfig) { c.Client.TokenEndpointAuth = OAuthAuthNone }, "s", false},
		"control char in id":     {func(c *OAuthConfig) { c.Client.ClientID = "a\nb" }, "s", false},
		"unknown flow":           {func(c *OAuthConfig) { c.Client.Flow = "implicit" }, "s", false},
		"param not on the list":  {func(c *OAuthConfig) { c.AuthorizeParams = map[string]string{"redirect_uri": "https://x"} }, "s", false},
		"response_type override": {func(c *OAuthConfig) { c.AuthorizeParams = map[string]string{"response_type": "token"} }, "s", false},
		"empty param value":      {func(c *OAuthConfig) { c.AuthorizeParams = map[string]string{"hd": ""} }, "s", false},
		"dynamic with client id": {func(c *OAuthConfig) { c.Client.Registration = OAuthRegistrationDynamic }, "", false},
		"dynamic with secret": {func(c *OAuthConfig) {
			c.Client = OAuthClientConfig{Registration: OAuthRegistrationDynamic, TokenEndpointAuth: OAuthAuthNone}
		}, "s", false},
		"dynamic code flow": {func(c *OAuthConfig) {
			c.Client = OAuthClientConfig{Registration: OAuthRegistrationDynamic, TokenEndpointAuth: OAuthAuthNone, Flow: OAuthFlowCode}
		}, "", true},
		"metadata document still": {func(c *OAuthConfig) { c.Client.Registration = OAuthRegistrationMetadataDocument }, "s", false},
	} {
		cfg := staticConfig(f)
		tc.edit(&cfg)
		_, err := e.PutOAuth(context.Background(), oauthID(strings.ReplaceAll(name, " ", "-")), cfg, nil, tc.secret)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%t", name, err, tc.ok)
		}
	}
}

func TestPutOAuth_StaticClientSecretIsSealedAndNeverRead(t *testing.T) {
	h := newStaticHarness(t)
	id := oauthID("gdocs")
	h.createStatic(t, id)
	row, err := h.st.CredentialDefGet(context.Background(), "t", "tenant", "", "gdocs")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(row.Definition), testStaticClientSecret) {
		t.Error("the client secret is stored in the clear")
	}
	m, err := h.e.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	list, err := h.e.List(context.Background(), "t", "tenant", "")
	if err != nil {
		t.Fatal(err)
	}
	for what, v := range map[string]any{"get": m, "list": list} {
		raw, _ := json.Marshal(v)
		if strings.Contains(string(raw), testStaticClientSecret) {
			t.Errorf("%s carries the client secret: %s", what, raw)
		}
	}
	if m.OAuth.Config.Client.ClientID != testStaticClientID {
		t.Errorf("get client_id = %q, want it shown", m.OAuth.Config.Client.ClientID)
	}
	_, sec := h.secretOf(t, id)
	if sec.ClientID != testStaticClientID || sec.ClientSecret != testStaticClientSecret {
		t.Error("the sealed secret does not hold the static client")
	}
}

func TestOAuthDiscover_StaticClientTakesItsIssuersEndpointsOnAnotherHost(t *testing.T) {
	h := newStaticHarness(t)
	c := &oauthClient{http: h.f.Client()}
	ep, err := c.discover(context.Background(), staticConfig(h.f))
	if err != nil {
		t.Fatalf("static: %v", err)
	}
	if ep.Token != h.f.Alt.URL+"/token" || ep.Authorization != h.f.Alt.URL+"/authorize" || ep.Registration != "" {
		t.Errorf("endpoints = %+v", ep)
	}
	// The same metadata for a dynamic client: its token endpoint is on a
	// third host, which the host rule refuses.
	h.f.Set(func(f *oauthtest.Server) {
		alt := f.Alt.URL
		f.MetaOverride = func(m map[string]any) { m["token_endpoint"] = alt + "/token" }
	})
	if _, err := c.discover(context.Background(), fakeConfig(h.f)); err == nil {
		t.Error("a dynamic client took a token endpoint off the issuer's and the resource's host")
	}
}

func TestOAuthDiscover_StaticClientStillRefusesHTTPAndAnUnlistedIssuer(t *testing.T) {
	f := oauthtest.New(t)
	c := &oauthClient{http: f.Client()}
	f.Set(func(f *oauthtest.Server) {
		f.MetaOverride = func(m map[string]any) { m["token_endpoint"] = "http://tokens.example.test/token" }
	})
	if _, err := c.discover(context.Background(), staticConfig(f)); err == nil {
		t.Error("a static client took an http token endpoint")
	}
	f.Set(func(f *oauthtest.Server) { f.MetaOverride = nil })
	cfg := staticConfig(f)
	cfg.Issuer = "https://issuer.example.test"
	if _, err := c.discover(context.Background(), cfg); err == nil {
		t.Error("a static client's issuer the resource does not list was taken")
	}
}

// Google's resource metadata lists its issuer with a trailing slash and its
// authorization server metadata without one: a static client's pinned
// issuer matches either; a dynamic client keeps the exact match.
func TestOAuthDiscover_StaticClientIssuerMatchesAcrossATrailingSlash(t *testing.T) {
	f := oauthtest.New(t)
	f.Set(func(f *oauthtest.Server) {
		issuer := f.Srv.URL + "/"
		f.PRMOverride = func(m map[string]any) { m["authorization_servers"] = []string{issuer} }
	})
	c := &oauthClient{http: f.Client()}
	ep, err := c.discover(context.Background(), staticConfig(f))
	if err != nil {
		t.Fatalf("static: %v", err)
	}
	if ep.Issuer != f.Srv.URL {
		t.Errorf("issuer %q, want the pinned %q", ep.Issuer, f.Srv.URL)
	}
	if _, err := c.discover(context.Background(), fakeConfig(f)); err == nil {
		t.Error("a dynamic client matched an issuer across a trailing slash")
	}
}

func TestOAuthCodeFlow_ConnectsAndRecordsTheStarter(t *testing.T) {
	h := newStaticHarness(t)
	id := oauthID("gdocs")
	authURL, state := h.startCode(t, id)
	u, _ := url.Parse(authURL)
	if u.Host != strings.TrimPrefix(h.f.Alt.URL, "https://") {
		t.Errorf("authorization URL host %q, want the issuer's authorization endpoint", u.Host)
	}
	q := u.Query()
	for k, want := range map[string]string{
		"response_type": "code", "client_id": testStaticClientID, "redirect_uri": testPublicURL + OAuthCallbackPath,
		"code_challenge_method": "S256", "resource": h.f.Resource(), "scope": "docs",
		"access_type": "offline", "prompt": "consent",
	} {
		if q.Get(k) != want {
			t.Errorf("authorization URL %s = %q, want %q", k, q.Get(k), want)
		}
	}
	if strings.Contains(authURL, testStaticClientSecret) {
		t.Error("the authorization URL carries the client secret")
	}
	for _, leak := range []string{`"t"`, "gdocs"} {
		if strings.Contains(state, leak) {
			t.Errorf("the state shows %s in the clear", leak)
		}
	}
	code, err := h.f.Approve(authURL)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.m.ConnectCallback(context.Background(), state, code, "", alice)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if res.Scope != "tenant" {
		t.Errorf("result scope %q", res.Scope)
	}
	r, sec := h.secretOf(t, id)
	if r.def.Status.State != OAuthConnected || sec.RefreshToken == "" || sec.CodeState != "" || sec.CodeVerifier != "" {
		t.Errorf("state %q, refresh held %t, code state left %t", r.def.Status.State, sec.RefreshToken != "", sec.CodeState != "")
	}
	if sec.ClientSecret != testStaticClientSecret {
		t.Error("the static client's secret was lost with the connect")
	}
	if n := h.f.Count("register"); n != 0 {
		t.Errorf("a static client registered %d times", n)
	}
	var form map[string][]string
	h.f.Set(func(f *oauthtest.Server) { form = f.TokenForms[len(f.TokenForms)-1] })
	if form["grant_type"][0] != "authorization_code" || form["client_secret"][0] != testStaticClientSecret || form["resource"][0] != h.f.Resource() {
		t.Errorf("exchange form = grant %v, resource %v", form["grant_type"], form["resource"])
	}
	h.sink.mu.Lock()
	defer h.sink.mu.Unlock()
	var found bool
	for _, ev := range h.sink.events {
		if ev.Action == "oauth_connected" {
			found = ev.OAuthFlow == OAuthFlowCode && ev.ActorSubject == "alice"
		}
	}
	if !found {
		t.Errorf("no oauth_connected (flow code, actor alice) in %v", h.sink.actions())
	}
}

func TestOAuthCodeFlow_ReplayedStateIsRefusedAndWritesNothing(t *testing.T) {
	h := newStaticHarness(t)
	id := oauthID("gdocs")
	authURL, state := h.startCode(t, id)
	code, _ := h.f.Approve(authURL)
	if _, err := h.m.ConnectCallback(context.Background(), state, code, "", alice); err != nil {
		t.Fatal(err)
	}
	before, _ := h.st.CredentialDefGet(context.Background(), "t", "tenant", "", "gdocs")
	tokens := h.f.Count("token")
	_, err := h.m.ConnectCallback(context.Background(), state, code, "", alice)
	if got := callbackReason(err); got != OAuthRefusedStateUnknown {
		t.Errorf("replay: reason %q (%v), want state_unknown", got, err)
	}
	after, _ := h.st.CredentialDefGet(context.Background(), "t", "tenant", "", "gdocs")
	if string(before.Definition) != string(after.Definition) || h.f.Count("token") != tokens {
		t.Error("a replayed callback wrote or exchanged")
	}
	if !slices.Contains(h.sink.actions(), "oauth_refused") {
		t.Errorf("actions %v, want oauth_refused", h.sink.actions())
	}
}

func TestOAuthCodeFlow_UnknownMismatchedOrSupersededStateIsRefused(t *testing.T) {
	h := newStaticHarness(t)
	id := oauthID("gdocs")
	authURL, state := h.startCode(t, id)
	random, env, _ := strings.Cut(state, ".")
	// Always another character: a fixed one is the original 1 time in 64.
	first := "A"
	if random[0] == 'A' {
		first = "B"
	}
	other := oauthID("other")
	_, otherState := h.startCode(t, other)
	_, otherEnv, _ := strings.Cut(otherState, ".")
	for name, s := range map[string]string{
		"empty":                 "",
		"garbage":               "not-a-state",
		"tampered random":       first + random[1:] + "." + env,
		"envelope of another":   random + "." + otherEnv,
		"no envelope":           random,
		"oversized":             strings.Repeat("a", maxCodeStateLen+1),
		"envelope only, sealed": "." + env,
	} {
		_, err := h.m.ConnectCallback(context.Background(), s, "code-x", "", alice)
		if got := callbackReason(err); got != OAuthRefusedStateUnknown {
			t.Errorf("%s: reason %q, want state_unknown", name, got)
		}
	}
	// A second start supersedes the first: the first state is spent.
	if _, err := h.m.ConnectStart(context.Background(), id, starterReq); err != nil {
		t.Fatal(err)
	}
	code, _ := h.f.Approve(authURL)
	if _, err := h.m.ConnectCallback(context.Background(), state, code, "", alice); callbackReason(err) != OAuthRefusedStateUnknown {
		t.Errorf("superseded state: %v, want state_unknown", err)
	}
	if n := h.f.Count("token"); n != 0 {
		t.Errorf("token endpoint called %d times for refused states", n)
	}
	if r, _ := h.e.getOAuth(context.Background(), id); r.def.Status.State != OAuthPendingConnect {
		t.Errorf("state %q after refused callbacks, want pending_connect", r.def.Status.State)
	}
}

func TestOAuthCodeFlow_ExpiredStateIsRefused(t *testing.T) {
	h := newStaticHarness(t)
	id := oauthID("gdocs")
	authURL, state := h.startCode(t, id)
	code, _ := h.f.Approve(authURL)
	h.clock.advance(oauthCodeTTL + time.Second)
	_, err := h.m.ConnectCallback(context.Background(), state, code, "", alice)
	if got := callbackReason(err); got != OAuthRefusedStateExpired {
		t.Errorf("reason %q, want state_expired", got)
	}
	if h.f.Count("token") != 0 {
		t.Error("an expired state was exchanged")
	}
	r, sec := h.secretOf(t, id)
	if r.def.Status.State != OAuthNeedsReauth || sec.CodeState != "" {
		t.Errorf("state %q, code state left %t; want needs_reauth and spent", r.def.Status.State, sec.CodeState != "")
	}
}

func TestOAuthCodeFlow_StatusCheckLapsesAnExpiredCodeFlow(t *testing.T) {
	h := newStaticHarness(t)
	id := oauthID("gdocs")
	h.startCode(t, id)
	h.clock.advance(oauthCodeTTL + time.Second)
	m, err := h.m.ConnectStatus(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if m.OAuth.Status.State != OAuthNeedsReauth {
		t.Errorf("state %q, want needs_reauth", m.OAuth.Status.State)
	}
}

func TestOAuthCodeFlow_FailedExchangeAndDeniedApprovalLoseTheConnect(t *testing.T) {
	h := newStaticHarness(t)
	id := oauthID("gdocs")
	_, state := h.startCode(t, id)
	_, err := h.m.ConnectCallback(context.Background(), state, "code-never-issued", "", alice)
	if got := callbackReason(err); got != OAuthRefusedExchange {
		t.Errorf("wrong code: reason %q, want exchange_failed", got)
	}
	if r, _ := h.e.getOAuth(context.Background(), id); r.def.Status.State != OAuthNeedsReauth || r.def.Status.LastError != "invalid_grant" {
		t.Errorf("after a failed exchange: %q (%s)", r.def.Status.State, r.def.Status.LastError)
	}
	_, state = h.startCode(t, id)
	_, err = h.m.ConnectCallback(context.Background(), state, "", "access_denied", alice)
	if got := callbackReason(err); got != OAuthRefusedAuthorization {
		t.Errorf("denied: reason %q, want authorization_refused", got)
	}
	if r, _ := h.e.getOAuth(context.Background(), id); r.def.Status.LastError != "access_denied" {
		t.Errorf("last error %q, want access_denied", r.def.Status.LastError)
	}
}

func TestOAuthCodeFlow_RefusedWithoutAPublicURL(t *testing.T) {
	h := newStaticHarness(t)
	h.m.SetPublicURL("")
	id := oauthID("gdocs")
	h.createStatic(t, id)
	if _, err := h.m.ConnectStart(context.Background(), id, OAuthConnectRequest{}); !errors.Is(err, ErrOAuthNoPublicURL) {
		t.Errorf("err = %v, want ErrOAuthNoPublicURL", err)
	}
	if h.f.Count("meta") != 0 {
		t.Error("a refused connect still discovered")
	}
}

func TestOAuthConnectStart_FlowRules(t *testing.T) {
	h := newStaticHarness(t)
	ctx := context.Background()
	cfg := staticConfig(h.f)
	cfg.Client.Flow = OAuthFlowCode
	if _, err := h.e.PutOAuth(ctx, oauthID("fixed"), cfg, nil, testStaticClientSecret); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.ConnectStart(ctx, oauthID("fixed"), OAuthConnectRequest{Flow: OAuthFlowDevice}); err == nil {
		t.Error("a connect overrode the flow the config fixes")
	}
}

func TestOAuthRefresh_StaticClientSendsItsSecretAndKeepsItOnInvalidClient(t *testing.T) {
	h := newStaticHarness(t)
	id := oauthID("gdocs")
	authURL, state := h.startCode(t, id)
	code, _ := h.f.Approve(authURL)
	if _, err := h.m.ConnectCallback(context.Background(), state, code, "", alice); err != nil {
		t.Fatal(err)
	}
	h.clock.advance(time.Hour)
	tok, err := h.m.flight(context.Background(), mustOAuthRow(t, h, id), "")
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if tok != h.f.LastAccess() {
		t.Error("the refresh did not hand out the new access token")
	}
	var form map[string][]string
	h.f.Set(func(f *oauthtest.Server) { form = f.TokenForms[len(f.TokenForms)-1] })
	if form["grant_type"][0] != "refresh_token" || form["client_id"][0] != testStaticClientID || form["client_secret"][0] != testStaticClientSecret {
		t.Errorf("refresh form grant %v client_id %v", form["grant_type"], form["client_id"])
	}
	// The owner's client is refused (deleted in the console): needs_reauth,
	// and the client is kept, never re-registered.
	h.f.AddStaticClient(testStaticClientID, "rotated-elsewhere")
	h.clock.advance(time.Hour)
	if _, err := h.m.flight(context.Background(), mustOAuthRow(t, h, id), ""); !errors.Is(err, ErrOAuthReauthRequired) {
		t.Fatalf("err = %v, want reauth", err)
	}
	r, sec := h.secretOf(t, id)
	if r.def.Status.LastError != "invalid_client" || sec.ClientSecret != testStaticClientSecret || sec.ClientID != testStaticClientID {
		t.Errorf("last error %q, client kept %t", r.def.Status.LastError, sec.ClientSecret == testStaticClientSecret)
	}
	if h.f.Count("register") != 0 {
		t.Error("a static client registered")
	}
}

func mustOAuthRow(t *testing.T, h *oauthHarness, id Identity) oauthRow {
	t.Helper()
	r, err := h.e.getOAuth(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestOAuthDeviceFlow_StaticClientConnectsWithoutRegistering(t *testing.T) {
	h := newOAuthHarness(t)
	h.f.AddStaticClient(testStaticClientID, testStaticClientSecret)
	id := oauthID("tv")
	cfg := staticConfig(h.f)
	cfg.Client.Flow = OAuthFlowDevice
	if _, err := h.e.PutOAuth(context.Background(), id, cfg, nil, testStaticClientSecret); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.ConnectStart(context.Background(), id, OAuthConnectRequest{}); err != nil {
		t.Fatal(err)
	}
	h.awaitPoller(t, id)
	if r, _ := h.e.getOAuth(context.Background(), id); r.def.Status.State != OAuthConnected {
		t.Errorf("state %q (%s)", r.def.Status.State, r.def.Status.LastError)
	}
	if h.f.Count("register") != 0 {
		t.Error("a static client registered")
	}
}

// A snapshot carries a static client's config but never its sealed secret:
// the restored credential is refused at connect with what to do.
func TestOAuthConnectStart_RestoredStaticClientWithoutItsSecretIsRefused(t *testing.T) {
	h := newStaticHarness(t)
	def, err := RestoredOAuthDefinition(OAuthCarried{Config: staticConfig(h.f), AllowedURLs: []string{h.f.Resource()}}, CleartextPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.CredentialDefPut(context.Background(), rowWith(oauthID("restored"), def)); err != nil {
		t.Fatal(err)
	}
	_, err = h.m.ConnectStart(context.Background(), oauthID("restored"), starterReq)
	if err == nil || !strings.Contains(err.Error(), "create it again") {
		t.Errorf("err = %v, want refused naming the fix", err)
	}
}

func rowWith(id Identity, def json.RawMessage) credentialdef.Row {
	r := rowKey(id)
	r.Backend, r.Definition = BackendInline, def
	return r
}

// Two callbacks with one state at once (a double-click, a replay racing the
// real one): the state is spent before the exchange, so the second is
// refused while the first is still exchanging, and the code is sent once.
func TestOAuthCodeFlow_ConcurrentCallbacksExchangeOnce(t *testing.T) {
	h := newStaticHarness(t)
	id := oauthID("gdocs")
	authURL, state := h.startCode(t, id)
	code, _ := h.f.Approve(authURL)
	h.f.Set(func(f *oauthtest.Server) { f.TokenDelay = 300 * time.Millisecond })
	done := make(chan error, 1)
	go func() {
		_, err := h.m.ConnectCallback(context.Background(), state, code, "", alice)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for h.f.Count("token") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the first callback never reached the token endpoint")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := h.m.ConnectCallback(context.Background(), state, code, "", alice); callbackReason(err) != OAuthRefusedStateUnknown {
		t.Errorf("second callback: %v, want state_unknown", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("first callback: %v", err)
	}
	if n := h.f.Count("token"); n != 1 {
		t.Errorf("the code was exchanged %d times, want once", n)
	}
}

// The callback is bound to the person who started the connect: from no
// session, another subject, or alice's name in another tenant, it stores
// nothing, never exchanges the code, and spends the state, so alice's own
// browser cannot then complete an attacker-steered approval either.
func TestOAuthCodeFlow_CallbackFromAnotherPersonIsRefusedAndSpendsTheState(t *testing.T) {
	for name, by := range map[string]OAuthCallbackPerson{
		"no session":     {},
		"other subject":  {Tenant: "acme", Subject: "mallory"},
		"other tenant":   {Tenant: "evil", Subject: "alice"},
		"subject prefix": {Tenant: "acme", Subject: "alic"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newStaticHarness(t)
			id := oauthID("gdocs")
			authURL, state := h.startCode(t, id)
			code, err := h.f.Approve(authURL)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.m.ConnectCallback(context.Background(), state, code, "", by); callbackReason(err) != OAuthRefusedSession {
				t.Fatalf("err = %v, want %s", err, OAuthRefusedSession)
			}
			if n := h.f.Count("token"); n != 0 {
				t.Errorf("the code was exchanged %d times", n)
			}
			r, sec := h.secretOf(t, id)
			if r.def.Status.State == OAuthConnected || sec.RefreshToken != "" || sec.CodeState != "" {
				t.Errorf("state %q, refresh held %t, state left %t", r.def.Status.State, sec.RefreshToken != "", sec.CodeState != "")
			}
			if _, err := h.m.ConnectCallback(context.Background(), state, code, "", alice); callbackReason(err) != OAuthRefusedStateUnknown {
				t.Errorf("after the refusal the starter's callback = %v, want %s", err, OAuthRefusedStateUnknown)
			}
		})
	}
}

// A code flow is bound to an authenticated principal: a start without one
// (open mode, a run with no principal) is refused before anything is written.
func TestOAuthConnectStart_CodeFlowWithoutAStarterIsRefused(t *testing.T) {
	h := newStaticHarness(t)
	id := oauthID("gdocs")
	h.createStatic(t, id)
	for _, req := range []OAuthConnectRequest{{}, {StartedBy: "alice"}, {StartedTenant: "acme"}} {
		if _, err := h.m.ConnectStart(context.Background(), id, req); !errors.Is(err, ErrOAuthCodeNoStarter) {
			t.Errorf("%+v: err = %v, want ErrOAuthCodeNoStarter", req, err)
		}
	}
	if _, sec := h.secretOf(t, id); sec.CodeState != "" {
		t.Error("a refused start left a state")
	}
}

// dynamicCodeHarness is a harness whose fake's endpoints are all on the
// issuer's host (a dynamic client keeps the host rule) and whose manager has
// a public URL.
func dynamicCodeHarness(t *testing.T) *oauthHarness {
	t.Helper()
	h := newOAuthHarness(t)
	h.m.SetPublicURL(testPublicURL)
	return h
}

// A dynamic client's code flow (RFC IM Q6) registers the callback as the
// client's redirect URI: an authorization server redirects only to a URI
// the client registered, so a loopback one would strand the connect.
func TestOAuthCodeFlow_DynamicClientRegistersTheCallbackAndConnects(t *testing.T) {
	h := dynamicCodeHarness(t)
	ctx := context.Background()
	id := oauthID("dyn")
	h.create(t, id)
	start, err := h.m.ConnectStart(ctx, id, OAuthConnectRequest{Flow: OAuthFlowCode, StartedTenant: "acme", StartedBy: "alice"})
	if err != nil {
		t.Fatalf("ConnectStart: %v", err)
	}
	if start.Flow != OAuthFlowCode || start.AuthorizationURL == "" {
		t.Fatalf("start = %+v, want a code flow", start)
	}
	callback := testPublicURL + OAuthCallbackPath
	var regs []map[string]any
	h.f.Set(func(f *oauthtest.Server) { regs = slices.Clone(f.Registrations) })
	if len(regs) != 1 {
		t.Fatalf("%d registrations, want 1", len(regs))
	}
	if got, _ := json.Marshal(regs[0]["redirect_uris"]); string(got) != `["`+callback+`"]` {
		t.Errorf("registered redirect_uris = %s, want [%q]", got, callback)
	}
	code, err := h.f.Approve(start.AuthorizationURL)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	u, _ := url.Parse(start.AuthorizationURL)
	if _, err := h.m.ConnectCallback(ctx, u.Query().Get("state"), code, "", alice); err != nil {
		t.Fatalf("callback: %v", err)
	}
	r, sec := h.secretOf(t, id)
	if r.def.Status.State != OAuthConnected || sec.RefreshToken == "" {
		t.Errorf("state %q, refresh held %t", r.def.Status.State, sec.RefreshToken != "")
	}
	// A second code flow reuses the registration that names the callback.
	if _, err := h.m.ConnectStart(ctx, id, OAuthConnectRequest{Flow: OAuthFlowCode, StartedTenant: "acme", StartedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	if n := h.f.Count("register"); n != 1 {
		t.Errorf("registered %d times, want once", n)
	}
}

// A dynamic client first registered for the device flow (a loopback
// redirect) registers again for a code flow, so the authorization server
// knows the callback.
func TestOAuthCodeFlow_DynamicClientRegisteredForDeviceRegistersAgain(t *testing.T) {
	h := dynamicCodeHarness(t)
	ctx := context.Background()
	id := oauthID("dyn")
	h.connect(t, id) // device flow, loopback registration
	start, err := h.m.ConnectStart(ctx, id, OAuthConnectRequest{Flow: OAuthFlowCode, StartedTenant: "acme", StartedBy: "alice"})
	if err != nil {
		t.Fatalf("ConnectStart: %v", err)
	}
	if n := h.f.Count("register"); n != 2 {
		t.Errorf("registered %d times, want 2 (device, then code)", n)
	}
	if _, err := h.f.Approve(start.AuthorizationURL); err != nil {
		t.Errorf("approve: %v (the client is not registered with the callback)", err)
	}
	_, sec := h.secretOf(t, id)
	if sec.RegisteredRedirect != testPublicURL+OAuthCallbackPath {
		t.Errorf("registered redirect %q", sec.RegisteredRedirect)
	}
}

// A dynamic client keeps the host rule for its authorization endpoint: one
// on another host is not used, the code flow is refused, and the device
// flow still connects.
func TestOAuthCodeFlow_DynamicClientRefusesAnAuthorizationEndpointOnAnotherHost(t *testing.T) {
	h := dynamicCodeHarness(t)
	h.f.Set(func(f *oauthtest.Server) {
		alt := f.Alt.URL
		f.MetaOverride = func(m map[string]any) { m["authorization_endpoint"] = alt + "/authorize" }
	})
	ctx := context.Background()
	id := oauthID("dyn")
	h.create(t, id)
	if _, err := h.m.ConnectStart(ctx, id, OAuthConnectRequest{Flow: OAuthFlowCode, StartedTenant: "acme", StartedBy: "alice"}); err == nil {
		t.Error("a dynamic client started a code flow at an authorization endpoint on another host")
	}
	h.connect(t, id)
}

// A dynamic registration the server forgot while the code flow ran
// (invalid_client at the exchange) is dropped, so the next connect
// registers again instead of offering the dead client forever.
func TestOAuthCodeFlow_DynamicClientForgottenAtTheExchangeRegistersAgain(t *testing.T) {
	h := dynamicCodeHarness(t)
	ctx := context.Background()
	id := oauthID("dyn")
	h.create(t, id)
	req := OAuthConnectRequest{Flow: OAuthFlowCode, StartedTenant: "acme", StartedBy: "alice"}
	start, err := h.m.ConnectStart(ctx, id, req)
	if err != nil {
		t.Fatal(err)
	}
	code, err := h.f.Approve(start.AuthorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	h.f.ForgetClients()
	u, _ := url.Parse(start.AuthorizationURL)
	if _, err := h.m.ConnectCallback(ctx, u.Query().Get("state"), code, "", alice); callbackReason(err) != OAuthRefusedExchange {
		t.Fatalf("callback err = %v, want exchange_failed", err)
	}
	start, err = h.m.ConnectStart(ctx, id, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.Approve(start.AuthorizationURL); err != nil {
		t.Errorf("approve after the registration was forgotten: %v", err)
	}
}

// An authorization server without the device grant (common for an MCP
// server's) still takes a dynamic client's code flow; only the device flow
// is refused there.
func TestOAuthCodeFlow_DynamicClientConnectsWhereThereIsNoDeviceGrant(t *testing.T) {
	h := dynamicCodeHarness(t)
	h.f.Set(func(f *oauthtest.Server) { f.NoDeviceGrant = true })
	ctx := context.Background()
	id := oauthID("dyn")
	h.create(t, id)
	if _, err := h.m.ConnectStart(ctx, id, OAuthConnectRequest{}); err == nil || !strings.Contains(err.Error(), "device_authorization_endpoint") {
		t.Errorf("device flow err = %v, want one naming the missing endpoint", err)
	}
	start, err := h.m.ConnectStart(ctx, id, OAuthConnectRequest{Flow: OAuthFlowCode, StartedTenant: "acme", StartedBy: "alice"})
	if err != nil {
		t.Fatalf("code flow: %v", err)
	}
	code, err := h.f.Approve(start.AuthorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(start.AuthorizationURL)
	if _, err := h.m.ConnectCallback(ctx, u.Query().Get("state"), code, "", alice); err != nil {
		t.Errorf("callback: %v", err)
	}
}
