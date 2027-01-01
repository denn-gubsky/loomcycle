package http

// oauth_server.go — RFC FL: loomcycle as an OAuth 2.0 authorization server for
// its own apps (loomboard's web SPA, Chrome extension and desktop app).
//
// An app sends the person to GET /v1/_oauth/authorize. loomcycle signs them in
// through its own login page and gates — the app never sees a password, a
// provider secret or the gate configuration — and hands the app a single-use
// code, which POST /v1/_oauth/token exchanges (with the PKCE verifier) for a
// short-lived access token and a rotating refresh token. The access token is
// an ordinary gate-issued user token (issueGateTokenFor), so loomcycle
// authorizes every call the app makes exactly as it authorizes the user
// anywhere else.
//
// The standards it follows: authorization code with PKCE S256 only (RFC 6749,
// RFC 7636), native-app redirects (RFC 8252), current practice (RFC 9700:
// exact redirect matching, refresh rotation with reuse detection), metadata
// (RFC 8414), revocation (RFC 7009) and the iss response parameter (RFC 9207).
//
// It has no consent screen (D3) — only operator-registered clients exist.
// Confidential clients (a server-side app with a secret) are in
// oauth_client_auth.go, and OpenID Connect for a client declared oidc: true
// (an id_token and a userinfo-only access token instead of the user token) in
// oauth_oidc.go.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
	"github.com/denn-gubsky/loomcycle/internal/webui/i18n"
)

const (
	// oauthCodeTTL is an authorization code's life (RFC FL §2): long enough
	// for the redirect and the exchange, short enough that a leaked one is
	// stale by the time anyone could use it.
	oauthCodeTTL = 60 * time.Second
	// oauthSecretBytes is the entropy of a code and of a refresh token.
	oauthSecretBytes = 32
	// oauthRefreshPrefix marks a refresh token so a secret scanner and a
	// person can tell it from an access token.
	oauthRefreshPrefix = "lcrt_"
	// oauthMaxFormBytes bounds the token and revoke request bodies.
	oauthMaxFormBytes = 16 << 10
	// oauthMaxStateLen bounds the opaque state an app round-trips.
	oauthMaxStateLen = 1024
	// Throttling per (client, source), like the other unauthenticated sign-in
	// routes. Generous: a NAT'd office refreshes through one address.
	oauthThrottleWindow = 10 * time.Minute
	oauthThrottleLimit  = 300
	// oauthAuthorizeProxyLimit bounds the authorize requests for one client of
	// a peer that names its clients but is not in auth.trusted_proxies
	// (startLimit.perPeer).
	oauthAuthorizeProxyLimit = 10 * oauthThrottleLimit
)

// Refusal reasons for a family, in its row and the audit record.
const (
	oauthRevokeCodeReuse      = sqlshared.OAuthReuseCode
	oauthRevokeRefreshReuse   = sqlshared.OAuthReuseRefresh
	oauthRevokeClientMismatch = "client_mismatch"
	oauthRevokeByApp          = "revoked_by_app"
	oauthRevokeClientRetired  = "client_retired"
	oauthRevokeUserDisabled   = "user_disabled"
	oauthRevokeSessionEnded   = "session_ended"
	// A gate's word ended the person's identity there (on_revoke: unlink),
	// or the gate left the config: the sign-ins made through it go too.
	oauthRevokeGateUnlinked = "gate_unlinked"
	oauthRevokeGateRemoved  = "gate_removed"
)

// hashOAuthSecret is a code's or a refresh token's row key. They are 256-bit
// random values, so a plain SHA-256 (as a session id has) is enough: a
// database read yields nothing that authenticates.
func hashOAuthSecret(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func newOAuthSecret() (string, error) {
	b := make([]byte, oauthSecretBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func newOAuthFamilyID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "fam_" + hex.EncodeToString(b), nil
}

// pkceS256Matches reports whether verifier hashes to challenge (RFC 7636
// §4.6), compared in constant time.
func pkceS256Matches(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// pkceUnreserved reports whether v is 43–128 characters of the PKCE alphabet
// (RFC 7636 §4.1). An S256 challenge is always exactly 43.
func pkceUnreserved(v string, min, max int) bool {
	if len(v) < min || len(v) > max {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~') {
			return false
		}
	}
	return true
}

// appClient resolves a client by id: a config client first, then a live
// ClientDef. ok is false when there is none (or it is retired); err is a
// store fault, which callers fail closed on.
func (s *Server) appClient(ctx context.Context, id string) (config.AppClient, bool, error) {
	if c, ok := s.cfg().ResolvedAuth.Client(id); ok {
		return c, true, nil
	}
	return s.clientDefAppClient(ctx, id)
}

// oauthIssuer is the issuer identifier (RFC 8414 §2): LOOMCYCLE_PUBLIC_URL,
// "" when it is not set.
func (s *Server) oauthIssuer() string {
	return strings.TrimRight(strings.TrimSpace(s.cfg().Env.PublicURL), "/")
}

// oauthAllowed counts one request for (client, source) that proved no client
// secret, and reports whether it may go ahead. A throttle read failure refuses.
// The source is never a client that an unlisted proxy names.
func (s *Server) oauthAllowed(ctx context.Context, r *http.Request, client string) bool {
	h, err := s.hasher()
	if err != nil {
		return false
	}
	key := "oauth:" + h.Hash("oauth-client-source\x00"+client+"\x00"+throttleSourceKey(s.clientSource(r)))
	return s.AuthGuard().Spend(ctx, key, oauthThrottleWindow, oauthThrottleLimit)
}

// oauthConfidentialAllowed authenticates a confidential client inside its two
// limits, and answers the request itself when it refuses. Its FAILED attempts
// count per client and address, against the limit every request had before: that
// is what bounds guesses at its secret. Once it has proved the secret there is
// nothing left to guess, and it counts per client against a much higher limit:
// an app's server renews every user's token from one address, and at 300 in ten
// minutes a few hundred users were enough to shut it out.
//
// The failures have a key of their own: oauthAllowed's also counts a client's
// userinfo calls, which must not use up its token requests.
func (s *Server) oauthConfidentialAllowed(w http.ResponseWriter, r *http.Request, client config.AppClient, cred oauthClientCred) bool {
	ctx := r.Context()
	h, err := s.hasher()
	if err != nil {
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return false
	}
	guard := s.AuthGuard()
	failKey := "oauth:" + h.Hash("oauth-client-fail\x00"+client.ID+"\x00"+throttleSourceKey(s.clientSource(r)))
	release, ok := guard.Checking(ctx, failKey)
	defer release()
	if !ok {
		oauthTooMany(w)
		return false
	}
	// Counted before the refusal is written: a wrong guess past the limit, or
	// one that could not be counted, is not told that it was wrong.
	if !s.oauthClientAuthenticated(w, r, client, cred, func() bool {
		n, err := guard.Count(ctx, failKey, oauthThrottleWindow, authguard.After(oauthThrottleLimit, oauthThrottleWindow))
		return err == nil && n <= oauthThrottleLimit
	}) {
		return false
	}
	release()
	if !guard.Spend(ctx, "oauth:"+h.Hash("oauth-client-proven\x00"+client.ID), oauthThrottleWindow, s.cfg().Auth.OAuth.RequestsPer10m()) {
		oauthTooMany(w)
		return false
	}
	return true
}

// oauthTooMany is the token endpoint's 429.
func oauthTooMany(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(int(oauthThrottleWindow/time.Second)))
	oauthTokenError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many requests; retry later")
}

// singleParams reads a form or query, refusing a parameter sent twice (RFC
// 6749 §3.1, §3.2): which copy a server picks is exactly the kind of
// ambiguity an attacker splits two parsers with.
func singleParams(v url.Values) (map[string]string, bool) {
	out := make(map[string]string, len(v))
	for k, vs := range v {
		if len(vs) != 1 {
			return nil, false
		}
		out[k] = vs[0]
	}
	return out, true
}

// ---- GET /v1/_oauth/authorize ----

// handleOAuthAuthorize starts or continues an app sign-in. Errors that cannot
// be sent back safely (an unknown client, a redirect_uri the client did not
// register) end on loomcycle's own page, so an attacker cannot use this route
// to redirect anywhere; every other error goes back to the app's registered
// redirect_uri, as RFC 6749 §4.1.2.1 asks.
func (s *Server) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	setOAuthPageHeaders(w)
	ctx := r.Context()
	if !s.authConfigured(ctx) {
		oauthErrorPage(w, r, http.StatusConflict, "oauth.off.title", "oauth.off.body")
		return
	}
	if s.store == nil {
		oauthErrorPage(w, r, http.StatusServiceUnavailable, "oauth.unavailable.title", "oauth.unavailable.store")
		return
	}
	q, ok := singleParams(r.URL.Query())
	if !ok {
		oauthErrorPage(w, r, http.StatusBadRequest, "oauth.invalid.title", "oauth.invalid.repeated")
		return
	}
	client, ok, err := s.appClient(ctx, q["client_id"])
	if err != nil {
		slog.Error("oauth: reading the client failed", "err", err)
		oauthErrorPage(w, r, http.StatusServiceUnavailable, "oauth.unavailable.title", "oauth.unavailable.retry")
		return
	}
	if !ok {
		oauthErrorPage(w, r, http.StatusBadRequest, "oauth.unknown.title", "oauth.unknown.body")
		return
	}
	// The redirect target is the client's registered URI (RegisteredRedirectURI
	// rebuilds it from the registration), never the request's string.
	redirectURI, redirectOK := client.RegisteredRedirectURI(q["redirect_uri"])
	if !redirectOK {
		s.recordAuthEvent(audit.Event{Action: "oauth_refused", AuthClient: client.ID, AuthReason: "redirect_uri", SourceAddr: s.clientSource(r)})
		oauthErrorPage(w, r, http.StatusBadRequest, "oauth.invalid.title", "oauth.invalid.redirect", "label", client.Label)
		return
	}
	state := q["state"]
	if len(state) > oauthMaxStateLen {
		oauthErrorPage(w, r, http.StatusBadRequest, "oauth.invalid.title", "oauth.invalid.state")
		return
	}
	back := func(code, desc string) { s.oauthRedirectError(w, r, client, redirectURI, state, code, desc) }
	if q["response_type"] != "code" {
		back("unsupported_response_type", "only response_type=code is supported")
		return
	}
	// PKCE is what binds a public client's code to it. A confidential client
	// authenticates at the token endpoint instead, so PKCE is optional for it
	// (RFC ID part C), but when sent it is checked in full.
	pkceAsked := q["code_challenge"] != "" || q["code_challenge_method"] != ""
	if pkceAsked || !client.Confidential {
		if q["code_challenge_method"] != "S256" {
			back("invalid_request", "PKCE with code_challenge_method=S256 is required")
			return
		}
		if !pkceUnreserved(q["code_challenge"], 43, 43) {
			back("invalid_request", "code_challenge must be a base64url SHA-256 (43 characters)")
			return
		}
	}
	// An OIDC client's request must ask for openid; its granted scope and
	// nonce ride on the code to the id_token. A plain client's scope and
	// nonce are ignored, as they always were.
	var oidcScope, nonce string
	if client.OIDC {
		var granted bool
		if oidcScope, granted = oidcGrantedScope(q["scope"]); !granted || len(q["scope"]) > oidcMaxScopeLen {
			back("invalid_scope", "an OpenID Connect client must ask for the openid scope")
			return
		}
		if code, desc := oidcRefusedAuthorize(q); code != "" {
			back(code, desc)
			return
		}
		if nonce = q["nonce"]; len(nonce) > oidcMaxNonceLen || strings.ContainsFunc(nonce, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
			back("invalid_request", "nonce must be at most 512 printable ASCII characters")
			return
		}
		if !s.oidcAvailable() {
			back("temporarily_unavailable", "OpenID Connect is not available on this server")
			return
		}
	}
	// A start, which takes no credential, so its count is apart from
	// oauthAllowed's.
	if !s.startAllowed(ctx, r, startLimit{name: "authorize\x00" + client.ID, window: oauthThrottleWindow,
		perClient: oauthThrottleLimit, perPeer: oauthAuthorizeProxyLimit}) {
		oauthErrorPage(w, r, http.StatusTooManyRequests, "oauth.throttled.title", "oauth.throttled.body")
		return
	}
	// The browser's session, if it has one. Without one, the person signs in
	// on loomcycle's login page, which comes back here with this same query
	// once they have (and, through its own same-site fetch, also finds a
	// session the browser already holds: SameSite=Strict keeps the cookie off
	// the cross-site navigation that brought the person here).
	id, ok := s.sessionIDFromCookie(r)
	var (
		p  auth.Principal
		ui uiAuth
	)
	if ok {
		p, ui, ok = s.sessionPrincipal(r, id)
	}
	req := appCodeRequest{client: client, redirectURI: redirectURI, challenge: q["code_challenge"], state: state,
		oidcScope: oidcScope, nonce: nonce, guestTenant: s.guestTenantAsked(client, q), prompt: freshPrompt(q["prompt"])}
	fresh := true
	if req.prompt != "" {
		// The app wants a sign-in made for this request; a session from
		// before it, live or not, is not one (oauth_fresh.go).
		var err error
		if fresh, err = s.sessionAnswersFreshRequest(w, r, q, ui.session); err != nil {
			slog.ErrorContext(ctx, "oauth: reading a new sign-in request failed", "err", err)
			back("temporarily_unavailable", "")
			return
		}
	}
	if !ok || ui.session == nil || !fresh {
		// A gate hint starts that gate's login here, so the person sees only
		// the provider and the app; any other hint is ignored. An OIDC
		// request skips it: the gate's waiting login keeps no scope or
		// nonce, while the login page comes back with this whole query. A
		// request for another tenant skips it for the same reason.
		if !client.OIDC && req.guestTenant == "" && s.startAppGateLogin(w, r, req, q["gate"]) {
			return
		}
		http.Redirect(w, r, "/ui/login?"+url.Values{"oauth": {r.URL.RawQuery}}.Encode(), http.StatusSeeOther)
		return
	}
	s.issueAppCode(w, r, req, p, ui)
}

// setOAuthPageHeaders are the headers of every answer of the browser half of
// an app sign-in: unframeable, never cached, and no Referer carrying a code.
func setOAuthPageHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
}

// appCodeRequest is a validated app authorize request: the client as resolved
// now, the redirect URI rebuilt from its registration, the PKCE challenge and
// the app's state.
type appCodeRequest struct {
	client      config.AppClient
	redirectURI string
	challenge   string
	state       string
	// oidcScope and nonce are an OIDC client's granted scope and nonce.
	oidcScope string
	nonce     string
	// prompt is "login" or "select_account" when the app asked for a new
	// sign-in, "" otherwise.
	prompt string
	// guestTenant is the tenant the person asks to enter as a guest; "" for
	// their own (guestTenantAsked).
	guestTenant string
}

// issueAppCode is the half of an app sign-in that runs once a session is in
// hand: the user checks, then the code, bound to the session, and the
// redirect to the app. Authorize calls it with the browser's session and a
// gate-hinted login's callback with the session it just created, so the two
// paths cannot drift apart.
func (s *Server) issueAppCode(w http.ResponseWriter, r *http.Request, req appCodeRequest, p auth.Principal, ui uiAuth) {
	ctx := r.Context()
	client, redirectURI, state := req.client, req.redirectURI, req.state
	back := func(code, desc string) { s.oauthRedirectError(w, r, client, redirectURI, state, code, desc) }
	sess := ui.session
	refuse := func(reason string) {
		s.recordAuthEvent(audit.Event{Action: "oauth_refused", ActorTenant: sess.TenantID, ActorSubject: sess.Subject,
			AuthGate: sess.Gate, AuthClient: client.ID, AuthReason: reason, SourceAddr: s.clientSource(r)})
	}
	// RFC FL D10: a tenant's client signs in only that tenant's people. Never
	// a code, and the person learns why on loomcycle's page, not the app's.
	if !client.ServesTenant(sess.TenantID) {
		refuse("tenant")
		oauthErrorPage(w, r, http.StatusForbidden, "oauth.tenant.title", "oauth.tenant.body", "label", client.Label)
		return
	}
	// A client that names its gates takes sign-ins through those alone: a
	// session from any other gate (a pasted token, say) never becomes a code.
	if !client.GateAllowed(sess.Gate) {
		refuse("gate")
		back("access_denied", "gate")
		return
	}
	if ui.pending {
		refuse("pending")
		back("access_denied", "pending")
		return
	}
	user, err := s.store.UserGet(ctx, sess.TenantID, sess.Subject)
	switch {
	case isNotFound(err):
		refuse("no_user")
		back("access_denied", "no_user")
		return
	case err != nil:
		slog.Error("oauth: reading the user failed", "err", err)
		back("temporarily_unavailable", "")
		return
	case user.Status == store.UserStatusPending:
		refuse("pending")
		back("access_denied", "pending")
		return
	case user.Status != "active":
		refuse("inactive")
		back("access_denied", "")
		return
	}
	// The token the sign-in mints never holds more than this session does:
	// its scopes now, its restrictions, and the client's own restrictions.
	restr, err := auth.ParseRestrictions(client.RestrictionsJSON)
	if err == nil {
		restr, err = restr.Within(p.Restrictions)
	}
	var rj string
	if err == nil {
		rj, err = auth.MarshalRestrictions(restr)
	}
	if err != nil {
		slog.Error("oauth: the client's restrictions do not compose", "client", client.ID, "err", err)
		back("server_error", "")
		return
	}
	scopeCap := append([]string{}, p.Scopes...)
	// From here the sign-in is whose the code is for: the person, or their
	// guest user in the tenant they asked for (RFC IP).
	tenant, subject, entered := sess.TenantID, sess.Subject, ""
	if req.guestTenant != "" && req.guestTenant != sess.TenantID {
		g, reason, err := s.guestEntry(ctx, client, *sess, req.guestTenant)
		if err == nil && reason == "" {
			scopeCap, err = guestScopeCap(p.Scopes, user.AccessMode)
		}
		if err != nil {
			slog.ErrorContext(ctx, "oauth: reading a guest membership failed", "err", err)
			back("temporarily_unavailable", "")
			return
		}
		if reason != "" {
			refuse("guest_" + reason)
			back("access_denied", reason)
			return
		}
		tenant, subject, entered = g.TenantID, g.Subject, g.TenantID
	}
	issuing, err := s.sessionIssuingGate(ctx, *sess)
	if err != nil {
		slog.ErrorContext(ctx, "oauth: reading the token behind the session failed", "err", err)
		back("temporarily_unavailable", "")
		return
	}
	code, err := newOAuthSecret()
	if err != nil {
		back("server_error", "")
		return
	}
	now := time.Now().UTC()
	if err := s.store.OAuthCodeCreate(ctx, store.OAuthCodeRow{
		CodeHash: hashOAuthSecret(code), ClientID: client.ID, RedirectURI: redirectURI, CodeChallenge: req.challenge,
		TenantID: tenant, Subject: subject, Gate: sess.Gate, AMR: sess.AMR, SessionHash: sess.SessionHash,
		ScopeCap: scopeCap, RestrictionsJSON: rj, CreatedAt: now, ExpiresAt: now.Add(oauthCodeTTL),
		OIDCScope: req.oidcScope, Nonce: req.nonce, IssuingGate: issuing,
	}); err != nil {
		slog.Error("oauth: storing a code failed", "err", err)
		back("server_error", "")
		return
	}
	s.recordAuthEvent(audit.Event{Action: "oauth_code_issued", ActorTenant: sess.TenantID, ActorSubject: sess.Subject,
		AuthGate: sess.Gate, AuthAMR: sess.AMR, AuthClient: client.ID, GuestTenant: entered, SourceAddr: s.clientSource(r)})
	s.oauthRedirect(w, r, client, redirectURI, url.Values{"code": {code}}, state)
}

// oauthRedirect sends the browser to the app's registered redirect_uri with
// params added to its query (RFC 6749 §3.1.2 keeps the registered query).
func (s *Server) oauthRedirect(w http.ResponseWriter, r *http.Request, client config.AppClient, redirectURI string, params url.Values, state string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		// A registered URI always parses; refuse rather than guess.
		oauthErrorPage(w, r, http.StatusInternalServerError, "oauth.failed.title", "oauth.invalid.return")
		return
	}
	q := u.Query()
	for k, vs := range params {
		q[k] = vs
	}
	if state != "" {
		q.Set("state", state)
	}
	if iss := s.clientIssuer(client); iss != "" {
		q.Set("iss", iss)
	}
	u.RawQuery = q.Encode()
	// Location only: http.Redirect would also echo the URL (and the code in
	// it) into an HTML body.
	w.Header().Set("Location", u.String())
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Server) oauthRedirectError(w http.ResponseWriter, r *http.Request, client config.AppClient, redirectURI, state, code, desc string) {
	p := url.Values{"error": {code}}
	if desc != "" {
		p.Set("error_description", desc)
	}
	s.oauthRedirect(w, r, client, redirectURI, p, state)
}

// oauthErrorPage is loomcycle's own page for an authorize error that must not
// go back to the app, worded in the reader's language (RFC HQ P10): titleKey
// and bodyKey name messages in internal/webui/i18n, args fill their
// placeholders (name, value, …).
func oauthErrorPage(w http.ResponseWriter, r *http.Request, status int, titleKey, bodyKey string, args ...string) {
	lang := i18n.Pick(r)
	title := i18n.T(lang, titleKey, args...)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Language", string(lang))
	// The language follows the cookie and Accept-Language: a cache must not
	// hand one reader's page to another.
	w.Header().Add("Vary", "Accept-Language, Cookie")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="%s"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">`+
		`<title>%s</title><style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#222}`+
		`h1{font-size:1.3rem}</style></head><body><h1>%s</h1><p>%s</p><p><a href="/ui/">%s</a></p></body></html>`,
		html.EscapeString(string(lang)), html.EscapeString(title), html.EscapeString(title), html.EscapeString(i18n.T(lang, bodyKey, args...)),
		html.EscapeString(i18n.T(lang, "oauth.home")))
}

// ---- POST /v1/_oauth/token ----

// oauthTokenError writes an RFC 6749 §5.2 error.
func oauthTokenError(w http.ResponseWriter, status int, code, desc string) {
	body := map[string]string{"error": code}
	if desc != "" {
		body["error_description"] = desc
	}
	writeJSON(w, status, body)
}

// oauthForm reads a token or revoke request: POST, form-encoded, nothing in
// the URL (a code or token must never travel in one), each parameter once,
// and a known client, authenticated when it is confidential (RFC ID part C:
// client_secret_basic or client_secret_post). The client's CORS origin is
// answered here, and a browser request from an origin the client did not
// allow is refused before anything is consumed; so is a request whose client
// authentication fails, so a wrong secret never burns a code.
func (s *Server) oauthForm(w http.ResponseWriter, r *http.Request) (map[string]string, config.AppClient, bool) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	if r.URL.RawQuery != "" {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "parameters go in the form body, never the URL")
		return nil, config.AppClient{}, false
	}
	ct := r.Header.Get("Content-Type")
	if mt, _, _ := strings.Cut(ct, ";"); strings.TrimSpace(strings.ToLower(mt)) != "application/x-www-form-urlencoded" {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "the body must be application/x-www-form-urlencoded")
		return nil, config.AppClient{}, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, oauthMaxFormBytes)
	if err := r.ParseForm(); err != nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "the form could not be read")
		return nil, config.AppClient{}, false
	}
	f, ok := singleParams(r.PostForm)
	if !ok {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "a parameter was sent more than once")
		return nil, config.AppClient{}, false
	}
	if s.store == nil {
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return nil, config.AppClient{}, false
	}
	cred, err := oauthClientCredentials(r, f)
	if err != nil {
		var ae *oauthAuthError
		if errors.As(err, &ae) && ae.invalidClient {
			h.Set("WWW-Authenticate", `Basic realm="loomcycle"`)
			oauthTokenError(w, http.StatusUnauthorized, "invalid_client", ae.msg)
		} else {
			oauthTokenError(w, http.StatusBadRequest, "invalid_request", err.Error())
		}
		return nil, config.AppClient{}, false
	}
	client, ok, err := s.appClient(r.Context(), cred.id)
	if err != nil {
		// The error text is not logged: the client id it may carry came out
		// of the Authorization header beside the secret, and CodeQL
		// (go/clear-text-logging) cannot tell the two halves apart.
		slog.Error("oauth: reading the client failed")
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return nil, config.AppClient{}, false
	}
	if !ok {
		oauthTokenError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
		return nil, config.AppClient{}, false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if !client.OriginAllowed(origin) {
			oauthTokenError(w, http.StatusForbidden, "invalid_client", "this origin may not call the token endpoint for this client")
			return nil, config.AppClient{}, false
		}
		h.Set("Access-Control-Allow-Origin", origin)
		h.Add("Vary", "Origin")
	}
	if client.Confidential {
		if !s.oauthConfidentialAllowed(w, r, client, cred) {
			return nil, config.AppClient{}, false
		}
		return f, client, true
	}
	if !s.oauthAllowed(r.Context(), r, client.ID) {
		oauthTooMany(w)
		return nil, config.AppClient{}, false
	}
	if !s.oauthClientAuthenticated(w, r, client, cred, nil) {
		return nil, config.AppClient{}, false
	}
	return f, client, true
}

// handleOAuthPreflight answers a CORS preflight for the token and revoke
// endpoints: an origin some client allows may POST a form. The real request
// is checked against its own client's origins again.
func (s *Server) handleOAuthPreflight(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin == "" || !s.anyClientAllowsOrigin(r.Context(), origin) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", origin)
	h.Add("Vary", "Origin")
	h.Set("Access-Control-Allow-Methods", "POST")
	h.Set("Access-Control-Allow-Headers", "Content-Type")
	h.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
}

// anyClientAllowsOrigin reports whether a config client or a live ClientDef
// lists origin.
func (s *Server) anyClientAllowsOrigin(ctx context.Context, origin string) bool {
	for _, c := range s.cfg().ResolvedAuth.Clients {
		if c.OriginAllowed(origin) {
			return true
		}
	}
	return s.clientDefsAllowOrigin(ctx, origin)
}

// oauthTokenResponse is RFC 6749 §5.1.
type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	// IDToken and Scope are an OpenID Connect sign-in's (RFC ID part C).
	IDToken string `json:"id_token,omitempty"`
	Scope   string `json:"scope,omitempty"`
}

func (s *Server) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	f, client, ok := s.oauthForm(w, r)
	if !ok {
		return
	}
	switch f["grant_type"] {
	case "authorization_code":
		s.oauthCodeGrant(w, r, f, client)
	case "refresh_token":
		s.oauthRefreshGrant(w, r, f, client)
	case "":
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "grant_type is required")
	default:
		oauthTokenError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token are supported")
	}
}

// oauthCodeGrant exchanges a code. The code is consumed before anything is
// checked, so whatever the outcome it is used up; a second presentation finds
// it used and revokes the family the first one created (RFC FL §5.3).
func (s *Server) oauthCodeGrant(w http.ResponseWriter, r *http.Request, f map[string]string, client config.AppClient) {
	ctx := r.Context()
	codeStr, redirectURI, verifier := f["code"], f["redirect_uri"], f["code_verifier"]
	if codeStr == "" || redirectURI == "" || verifier == "" && !client.Confidential {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "code, redirect_uri and code_verifier are required")
		return
	}
	if verifier != "" && !pkceUnreserved(verifier, 43, 128) {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "code_verifier must be 43 to 128 characters of the PKCE alphabet")
		return
	}
	famID, err := newOAuthFamilyID()
	if err != nil {
		oauthTokenError(w, http.StatusInternalServerError, "server_error", "")
		return
	}
	now := time.Now().UTC()
	code, first, err := s.store.OAuthCodeConsume(ctx, hashOAuthSecret(codeStr), famID, now)
	if err != nil {
		if isNotFound(err) {
			oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
			return
		}
		slog.Error("oauth: consuming a code failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	refused := func(reason string) {
		s.recordAuthEvent(audit.Event{Action: "oauth_token_refused", TargetTenant: code.TenantID, TargetSubject: code.Subject,
			AuthGate: code.Gate, AuthClient: client.ID, AuthReason: reason, SourceAddr: s.clientSource(r)})
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
	}
	if !first {
		// A replayed code: whoever has it is not (only) the app. End the
		// sign-in it produced, on every replica.
		// The alarm once — on the first reuse recorded on the sign-in, even
		// if it had already ended for another reason; a repeat of the same
		// stale code is an observation, queued, so replaying it in a loop
		// cannot hold the tenant's audit chain.
		action := "oauth_code_reuse"
		if !s.revokeAppFamilyForReuse(ctx, code.ClientID, code.FamilyID, oauthRevokeCodeReuse) {
			action = "oauth_code_reuse_repeat"
		}
		s.recordAuthEvent(audit.Event{Action: action, TargetTenant: code.TenantID, TargetSubject: code.Subject,
			AuthGate: code.Gate, AuthClient: code.ClientID, AuthRecordID: code.FamilyID, SourceAddr: s.clientSource(r)})
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
		return
	}
	switch {
	case code.ClientID != client.ID:
		refused("client")
		return
	case !now.Before(code.ExpiresAt):
		refused("expired")
		return
	case code.RedirectURI != redirectURI:
		refused("redirect_uri")
		return
	case !codePKCEHolds(code.CodeChallenge, verifier, client):
		refused("pkce")
		return
	case !client.ServesTenant(code.TenantID):
		refused("tenant")
		return
	case !client.GateAllowed(code.Gate):
		// allowed_gates narrowed between authorize and the exchange.
		refused("gate")
		return
	case (code.OIDCScope != "") != client.OIDC:
		// The client's oidc setting changed since the code was issued: an
		// OIDC code never becomes an API bearer, and a plain one never an
		// id_token.
		refused("client_kind")
		return
	case !s.codeSessionLive(ctx, code, now):
		// The person signed out (or the session ended) between approving
		// the sign-in and the app exchanging the code.
		refused("session")
		return
	}
	if reason, err := s.guestSignInRefusal(ctx, client, code.TenantID, code.Subject, code.Gate); err != nil {
		slog.ErrorContext(ctx, "oauth: reading a guest membership failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	} else if reason != "" {
		refused("guest_" + reason)
		return
	}
	idleEnd, absEnd := now.Add(client.RefreshIdle), now.Add(client.RefreshAbs)
	tokenEnd, err := s.pastedTokenEnd(ctx, code)
	if err != nil {
		slog.ErrorContext(ctx, "oauth: reading the token behind the approving session failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	if !tokenEnd.IsZero() {
		if tokenEnd.Before(absEnd) {
			absEnd = tokenEnd
		}
		if tokenEnd.Before(idleEnd) {
			idleEnd = tokenEnd
		}
	}
	fam := store.OAuthFamilyRow{
		FamilyID: famID, ClientID: client.ID, TenantID: code.TenantID, Subject: code.Subject, Gate: code.Gate,
		AMR: code.AMR, ScopeCap: code.ScopeCap, RestrictionsJSON: code.RestrictionsJSON, CreatedAt: now, LastUsedAt: now,
		IdleExpiresAt: idleEnd, AbsoluteExpiresAt: absEnd,
		ClientConfidential: client.Confidential, OIDCScope: code.OIDCScope, IssuingGate: code.IssuingGate,
	}
	if err := s.store.OAuthFamilyCreate(ctx, fam); err != nil {
		var conflict *store.ErrConflict
		if errors.As(err, &conflict) {
			// Revoked by a replay of this code before it existed.
			refused("revoked")
			return
		}
		slog.Error("oauth: creating a refresh family failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	// The session is asked again now that the family exists: a credential
	// change that ended every sign-in between the check above and the
	// create could not see this family, but it ended the session first or
	// will end the family in its second pass (endSubjectCredentials).
	if !s.codeSessionLive(ctx, code, time.Now().UTC()) {
		s.revokeAppFamily(ctx, client.ID, famID, oauthRevokeSessionEnded)
		refused("session")
		return
	}
	s.oauthIssue(w, r, client, fam, "authorization_code", code.Nonce)
}

// pastedTokenEnd is when the token behind the approving session expires, zero
// when the session was not opened with one or the token never expires. The
// sign-in ends no later (pinDeviceApproval holds a device approval the same
// way), so a pasted token never becomes a sign-in that outlives it. That also
// bounds one an unlink cannot find: a row from before IssuingGate was recorded.
func (s *Server) pastedTokenEnd(ctx context.Context, code store.OAuthCodeRow) (time.Time, error) {
	sess, err := s.store.UISessionGet(ctx, code.SessionHash)
	if err != nil {
		return time.Time{}, err
	}
	if sess.CredKind != credKindToken {
		return time.Time{}, nil
	}
	tr, err := s.store.OperatorTokenDefGet(ctx, sess.CredRef)
	if err != nil {
		return time.Time{}, err
	}
	return tr.ExpiresAt, nil
}

// sessionIssuingGate is the gate that issued the token sess was opened with,
// "" when it was opened another way or no gate issued the token. An app access
// token names the gate its sign-in records; when that sign-in came from a
// pasted token itself, the gate behind it is the answer.
func (s *Server) sessionIssuingGate(ctx context.Context, sess store.UISessionRow) (string, error) {
	if sess.CredKind != credKindToken {
		return "", nil
	}
	tr, err := s.store.OperatorTokenDefGet(ctx, sess.CredRef)
	if err != nil {
		return "", err
	}
	if tr.OAuthFamily != "" {
		fam, err := s.store.OAuthFamilyGet(ctx, tr.OAuthFamily)
		if err != nil && !isNotFound(err) {
			return "", err
		}
		if fam.IssuingGate != "" {
			return fam.IssuingGate, nil
		}
	}
	return tr.IssuedByGate, nil
}

// appAccessTTL is how long an access token of fam minted now may live: the
// client's lifetime, held to the sign-in's own end so no token outlives it.
// Zero means the sign-in is ending and must be refused: issueGateTokenFor
// reads a zero lifetime as "the gate's longest". A second is kept back, so an
// expiry stamped a moment later stays inside the end.
func appAccessTTL(client config.AppClient, fam store.OAuthFamilyRow, now time.Time) time.Duration {
	left := fam.AbsoluteExpiresAt.Sub(now).Truncate(time.Second) - time.Second
	switch {
	case left <= 0:
		return 0
	case left < client.AccessTTL:
		return left
	}
	return client.AccessTTL
}

// codeSessionLive reports whether the session that approved code still
// stands, for the same person (a guest's code: their home user). A store
// fault refuses.
func (s *Server) codeSessionLive(ctx context.Context, code store.OAuthCodeRow, now time.Time) bool {
	row, err := s.store.UISessionGet(ctx, code.SessionHash)
	if err != nil {
		return false
	}
	if !row.RevokedAt.IsZero() || !now.Before(sessionExpiresAt(row, s.cfg().ResolvedAuth)) ||
		!s.codeApprovedBy(ctx, row, code) {
		return false
	}
	// A passkey session stands only while its passkey does: a removed or
	// flagged one fails here even when ending its sessions faulted. The
	// session's MAC cannot be re-checked without its id, which a code does
	// not hold; the credential id the row names is what is asked.
	if row.CredKind == credKindPasskey {
		_, ok, _ := s.passkeySessionPrincipal(ctx, row, func(string) bool { return true })
		return ok
	}
	// An identity session stands only while its identity at the gate does:
	// an external gate's unlink (on_revoke: unlink) removes the identity
	// and keeps the user, so the user checks above still pass. Asked again
	// after the family is written, as the session is, so a code redeemed
	// while the unlink ran ends itself.
	if row.CredKind == credKindIdentity {
		_, err := s.sessionIdentityRow(ctx, row.TenantID, row.Subject, row.Gate)
		return err == nil
	}
	// A session from a pasted token stands only while that token does, as on
	// its own requests: a retired one signs in to no app.
	if row.CredKind == credKindToken {
		tr, err := s.store.OperatorTokenDefGet(ctx, row.CredRef)
		return err == nil && tr.ValidAt(now)
	}
	return true
}

// oauthRefreshGrant rotates a refresh token. A used one presented again
// revokes its whole family (reuse detection, RFC 9700 §4.14).
func (s *Server) oauthRefreshGrant(w http.ResponseWriter, r *http.Request, f map[string]string, client config.AppClient) {
	ctx := r.Context()
	rt := f["refresh_token"]
	if rt == "" {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
		return
	}
	now := time.Now().UTC()
	tok, first, err := s.store.OAuthRefreshUse(ctx, hashOAuthSecret(rt), now)
	if err == nil {
		var fam store.OAuthFamilyRow
		fam, err = s.store.OAuthFamilyGet(ctx, tok.FamilyID)
		if err == nil {
			s.oauthRefreshFamily(w, r, client, fam, first, now)
			return
		}
	}
	if isNotFound(err) {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
		return
	}
	slog.Error("oauth: reading a refresh token failed", "err", err)
	oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
}

func (s *Server) oauthRefreshFamily(w http.ResponseWriter, r *http.Request, client config.AppClient, fam store.OAuthFamilyRow, first bool, now time.Time) {
	ctx := r.Context()
	refused := func(reason string) {
		s.recordAuthEvent(audit.Event{Action: "oauth_token_refused", TargetTenant: fam.TenantID, TargetSubject: fam.Subject,
			AuthGate: fam.Gate, AuthClient: client.ID, AuthRecordID: fam.FamilyID, AuthReason: reason, SourceAddr: s.clientSource(r)})
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
	}
	if fam.ClientID != client.ID {
		// A refresh token is bound to its client (RFC 6749 §10.4); another
		// client holding it means it leaked.
		// Ending the sign-in is an alarm, written at once — when this call
		// ended it; the stale token presented again only counts as refused.
		if s.revokeAppFamily(ctx, fam.ClientID, fam.FamilyID, oauthRevokeClientMismatch) {
			s.recordAuthEvent(audit.Event{Action: "oauth_client_mismatch", TargetTenant: fam.TenantID, TargetSubject: fam.Subject,
				AuthGate: fam.Gate, AuthClient: client.ID, AuthRecordID: fam.FamilyID, SourceAddr: s.clientSource(r)})
		}
		refused("client")
		return
	}
	if !first {
		// As for a replayed code: the alarm once, repeats as observations.
		action := "oauth_refresh_reuse"
		if !s.revokeAppFamilyForReuse(ctx, fam.ClientID, fam.FamilyID, oauthRevokeRefreshReuse) {
			action = "oauth_refresh_reuse_repeat"
		}
		s.recordAuthEvent(audit.Event{Action: action, TargetTenant: fam.TenantID, TargetSubject: fam.Subject,
			AuthGate: fam.Gate, AuthClient: fam.ClientID, AuthRecordID: fam.FamilyID, SourceAddr: s.clientSource(r)})
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
		return
	}
	if !fam.RevokedAt.IsZero() {
		refused("revoked")
		return
	}
	if !now.Before(appFamilyExpiresAt(fam, client)) {
		refused("expired")
		return
	}
	if !client.ServesTenant(fam.TenantID) {
		refused("tenant")
		return
	}
	if !client.GateAllowed(fam.Gate) {
		refused("gate")
		return
	}
	// A sign-in made by a confidential client is refreshed only by a client
	// that still authenticates (RFC ID part C): a config edit or update that
	// made it public must not let anyone holding the refresh token go on
	// with no secret.
	if fam.ClientConfidential && !client.Confidential {
		refused("client_kind")
		return
	}
	// An OIDC sign-in is refreshed only by a client still OIDC, and only
	// with offline_access; a plain one never by a client that became OIDC
	// (RFC ID part C), so neither kind turns into the other.
	if (fam.OIDCScope != "") != client.OIDC {
		refused("client_kind")
		return
	}
	if fam.OIDCScope != "" && !oidcHasScope(fam.OIDCScope, oidcScopeOffline) {
		refused("scope")
		return
	}
	if reason, err := s.guestSignInRefusal(ctx, client, fam.TenantID, fam.Subject, fam.Gate); err != nil {
		slog.ErrorContext(ctx, "oauth: reading a guest membership failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	} else if reason != "" {
		refused("guest_" + reason)
		return
	}
	idle := now.Add(client.RefreshIdle)
	if idle.After(fam.AbsoluteExpiresAt) {
		idle = fam.AbsoluteExpiresAt
	}
	if err := s.store.OAuthFamilyTouch(ctx, fam.FamilyID, now, idle); err != nil {
		slog.Warn("oauth: recording a refresh failed", "err", err)
	}
	s.oauthIssue(w, r, client, fam, "refresh_token", "")
}

// appFamilyExpiresAt is when a family's refresh stops working: its own idle
// and absolute times, held to the client's current lifetimes too, so an
// operator who shortens them shortens the sign-ins already issued.
func appFamilyExpiresAt(fam store.OAuthFamilyRow, client config.AppClient) time.Time {
	end := fam.AbsoluteExpiresAt
	for _, t := range []time.Time{fam.IdleExpiresAt, fam.CreatedAt.Add(client.RefreshAbs), fam.LastUsedAt.Add(client.RefreshIdle)} {
		if t.Before(end) {
			end = t
		}
	}
	return end
}

// oauthIssue mints an access token and a new refresh token in fam and writes
// the token response. It re-reads the family afterwards: a replay that
// revoked it while the tokens were being minted must not leave them live.
//
// An OpenID Connect sign-in (fam.OIDCScope set) is answered by oidcIssue
// instead, with nonce, and never gets a loomcycle API bearer.
func (s *Server) oauthIssue(w http.ResponseWriter, r *http.Request, client config.AppClient, fam store.OAuthFamilyRow, grant, nonce string) {
	if fam.OIDCScope != "" {
		s.oidcIssue(w, r, client, fam, grant, nonce)
		return
	}
	ctx := r.Context()
	restr, err := auth.ParseRestrictions(fam.RestrictionsJSON)
	if err != nil {
		slog.Error("oauth: a family's restrictions are unreadable (refusing)", "family", fam.FamilyID, "err", err)
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
		return
	}
	scopeCap := fam.ScopeCap
	if scopeCap == nil {
		scopeCap = []string{}
	}
	ttl := appAccessTTL(client, fam, time.Now())
	if ttl <= 0 {
		s.recordAuthEvent(audit.Event{Action: "oauth_token_refused", TargetTenant: fam.TenantID, TargetSubject: fam.Subject,
			AuthGate: fam.Gate, AuthClient: client.ID, AuthRecordID: fam.FamilyID, AuthReason: "expired", SourceAddr: s.clientSource(r)})
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
		return
	}
	access, row, err := s.issueGateTokenFor(ctx, gateTokenSpec{
		tenant: fam.TenantID, subject: fam.Subject, gate: fam.Gate, ttl: ttl, restrictions: restr,
		scopeCap: scopeCap, oauthClient: client.ID, oauthFamily: fam.FamilyID,
	})
	if err != nil {
		if errors.Is(err, errGateTokenUser) || errors.Is(err, errGateTokenGate) {
			// The user is no longer active, holds no scope the session did, or
			// the gate that signed them in was taken out of the config.
			s.recordAuthEvent(audit.Event{Action: "oauth_token_refused", TargetTenant: fam.TenantID, TargetSubject: fam.Subject,
				AuthGate: fam.Gate, AuthClient: client.ID, AuthRecordID: fam.FamilyID, AuthReason: "user", SourceAddr: s.clientSource(r)})
			oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
			return
		}
		slog.Error("oauth: minting an access token failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	refresh, err := newOAuthSecret()
	if err == nil {
		refresh = oauthRefreshPrefix + refresh
		err = s.store.OAuthRefreshCreate(ctx, store.OAuthRefreshRow{TokenHash: hashOAuthSecret(refresh), FamilyID: fam.FamilyID, CreatedAt: time.Now().UTC()})
	}
	if err != nil {
		s.retireAppToken(ctx, row.DefID)
		slog.Error("oauth: storing a refresh token failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	if cur, err := s.store.OAuthFamilyGet(ctx, fam.FamilyID); err != nil || !cur.RevokedAt.IsZero() {
		s.revokeAppFamily(ctx, client.ID, fam.FamilyID, oauthRevokeCodeReuse)
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
		return
	}
	s.recordAuthEvent(audit.Event{Action: "oauth_token_issued", TargetTenant: fam.TenantID, TargetSubject: fam.Subject,
		AuthGate: fam.Gate, AuthAMR: fam.AMR, AuthClient: client.ID, AuthRecordID: fam.FamilyID, AuthReason: grant,
		TargetDefID: row.DefID, SourceAddr: s.clientSource(r)})
	s.recordGuestEntered(ctx, r, client, fam, grant)
	writeJSON(w, http.StatusOK, oauthTokenResponse{
		AccessToken: access, TokenType: "Bearer", ExpiresIn: int64(time.Until(row.ExpiresAt).Round(time.Second) / time.Second),
		RefreshToken: refresh,
	})
}

// revokeAppFamily ends a sign-in: the family is revoked (a tombstone if it
// does not exist yet) and its access tokens retired, and every replica's
// token cache is flushed so none keeps answering for them. It reports
// whether this call revoked the family — false when it was already revoked —
// so a caller records the alarm once; a failed revoke counts as a change, so
// its alarm is never demoted.
func (s *Server) revokeAppFamily(ctx context.Context, clientID, familyID, reason string) bool {
	if familyID == "" {
		return false
	}
	now := time.Now().UTC()
	changed, err := s.store.OAuthFamilyRevoke(ctx, familyID, reason, now)
	if err != nil {
		slog.Error("oauth: revoking a family failed", "family", familyID, "err", err)
		changed = true
	}
	if clientID != "" {
		if _, err := s.store.OAuthTokenRetire(ctx, clientID, familyID, now); err != nil {
			slog.Error("oauth: retiring a family's tokens failed", "family", familyID, "err", err)
		}
	}
	s.invalidateTokenCache(ctx)
	return changed
}

// revokeAppFamilyForReuse is revokeAppFamily for a replayed code or refresh
// token: it ends the sign-in and reports whether this is the first reuse
// recorded on it (OAuthFamilyRevokeForReuse), whatever ended it before. A
// failed write counts as first, so its alarm is never demoted.
func (s *Server) revokeAppFamilyForReuse(ctx context.Context, clientID, familyID, reason string) bool {
	if familyID == "" {
		return false
	}
	now := time.Now().UTC()
	first, err := s.store.OAuthFamilyRevokeForReuse(ctx, familyID, reason, now)
	if err != nil {
		slog.Error("oauth: revoking a reused family failed", "family", familyID, "err", err)
		first = true
	}
	if clientID != "" {
		if _, err := s.store.OAuthTokenRetire(ctx, clientID, familyID, now); err != nil {
			slog.Error("oauth: retiring a family's tokens failed", "family", familyID, "err", err)
		}
	}
	s.invalidateTokenCache(ctx)
	return first
}

// endSubjectAppSignIns ends every app sign-in of a user being disabled or
// erased: each live refresh-token family is revoked, then every access token
// the user holds from a sign-in that is no longer live is retired, and every
// replica's token cache is flushed. A re-enable restores none of them: the
// person signs in to each app again.
//
// The retirement reads the families, not the ids the revoke returned, and
// runs even when the revoke failed: a call retried after a partial failure
// (families revoked, tokens still live) finishes the job.
//
// It runs BEFORE the user's other tokens are retired. A refresh racing the
// disable then either minted before the revoke, and its token is retired
// here, or reads the family as revoked when it re-reads it after minting
// (oauthIssue) and retires its own token. Run after the token retirement
// instead, a refresh that finished in between left an access token that
// outlived the disable and worked again after a re-enable.
func (s *Server) endSubjectAppSignIns(ctx context.Context, tenant, subject string) error {
	now := time.Now().UTC()
	_, revokeErr := s.store.OAuthFamilyRevokeSubject(ctx, tenant, subject, oauthRevokeUserDisabled, now)
	return errors.Join(revokeErr, s.retireEndedSignInTokens(ctx, tenant, subject, now))
}

// retireEndedSignInTokens retires the subject's app access tokens whose
// sign-in has ended, and flushes every replica's token cache.
func (s *Server) retireEndedSignInTokens(ctx context.Context, tenant, subject string, now time.Time) error {
	_, err := s.store.OAuthTokenRetireEndedSignIns(ctx, tenant, subject, now)
	s.invalidateTokenCache(ctx)
	return err
}

// endAppSignInsBeforeReEnable ends the app sign-ins of a user about to be
// re-enabled from disabled. None can be made while the user is disabled, so
// one live now came from a code exchange that raced the disable: ending it
// keeps "a re-enable restores no app sign-in" true for that window too. A
// user who is not disabled (a no-op PATCH, a pending approval) keeps its
// sign-ins.
func (s *Server) endAppSignInsBeforeReEnable(ctx context.Context, tenant, subject string) error {
	u, err := s.store.UserGet(ctx, tenant, subject)
	if err != nil || u.Status != "disabled" {
		return nil // a missing user is the handler's to report
	}
	_, err = s.endSubjectCredentials(ctx, tenant, subject, teardownReEnable)
	return err
}

// retireAppToken retires one access token at once.
func (s *Server) retireAppToken(ctx context.Context, defID string) {
	if err := s.store.OperatorTokenDefSetRetiredAt(ctx, defID, time.Now().UTC()); err != nil {
		slog.Error("oauth: retiring an access token failed", "def_id", defID, "err", err)
	}
	s.invalidateTokenCache(ctx)
}

// ---- POST /v1/_oauth/revoke (RFC 7009) ----

// handleOAuthRevoke revokes a refresh token (its whole family) or an access
// token the client was issued. It answers 200 for a token it does not know or
// that belongs to another client: the answer must not tell a caller which
// tokens exist (RFC 7009 §2.2).
func (s *Server) handleOAuthRevoke(w http.ResponseWriter, r *http.Request) {
	f, client, ok := s.oauthForm(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	tok := f["token"]
	if tok == "" {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "token is required")
		return
	}
	if strings.HasPrefix(tok, oauthRefreshPrefix) {
		rt, err := s.store.OAuthRefreshGet(ctx, hashOAuthSecret(tok))
		if err != nil && !isNotFound(err) {
			slog.Error("oauth: reading a refresh token failed", "err", err)
			oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
			return
		}
		if err == nil {
			fam, err := s.store.OAuthFamilyGet(ctx, rt.FamilyID)
			if err == nil && fam.ClientID == client.ID {
				action := "oauth_revoked"
				if !s.revokeAppFamily(ctx, client.ID, fam.FamilyID, oauthRevokeByApp) {
					action = "oauth_revoke_repeat" // already ended: nothing changed
				}
				s.recordAuthEvent(audit.Event{Action: action, TargetTenant: fam.TenantID, TargetSubject: fam.Subject,
					AuthGate: fam.Gate, AuthClient: client.ID, AuthRecordID: fam.FamilyID, AuthReason: "refresh_token",
					SourceAddr: s.clientSource(r)})
			}
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if s.oidcRevokeAccess(r, client, tok) {
		w.WriteHeader(http.StatusOK)
		return
	}
	h, err := s.hasher()
	if err != nil {
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	row, err := s.tokenRowByBearer(ctx, h, tok)
	if err != nil && !isNotFound(err) {
		slog.Error("oauth: reading an access token failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	if err == nil && row.OAuthClient == client.ID && row.ValidAt(time.Now()) {
		s.retireAppToken(ctx, row.DefID)
		s.recordAuthEvent(audit.Event{Action: "oauth_revoked", TargetTenant: row.TenantID, TargetSubject: row.Subject,
			AuthGate: row.IssuedByGate, AuthClient: client.ID, AuthRecordID: row.OAuthFamily, AuthReason: "access_token",
			TargetDefID: row.DefID, SourceAddr: s.clientSource(r)})
	}
	w.WriteHeader(http.StatusOK)
}

// ---- GET /.well-known/oauth-authorization-server (RFC 8414) ----

func (s *Server) handleOAuthMetadata(w http.ResponseWriter, r *http.Request) {
	iss := s.oauthIssuer()
	if iss == "" {
		writeJSONError(w, http.StatusNotFound, "oauth_issuer_unset",
			"set LOOMCYCLE_PUBLIC_URL to this server's public address to publish its authorization server metadata")
		return
	}
	// Public, credential-free metadata a browser app reads cross-origin.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         iss,
		"authorization_endpoint":                         iss + "/v1/_oauth/authorize",
		"token_endpoint":                                 iss + "/v1/_oauth/token",
		"revocation_endpoint":                            iss + "/v1/_oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          oauthClientAuthMethods,
		"revocation_endpoint_auth_methods_supported":     oauthClientAuthMethods,
		"authorization_response_iss_parameter_supported": true,
	})
}

// ---- the login page and whoami ----

// loginApp is the app a login page is signing a person in to, from the
// authorize query it was handed (?oauth=), where the person will be sent, and
// the theme the app named (appUITheme). ok is false when the query names no
// registered client and redirect_uri.
func (s *Server) loginApp(r *http.Request) (app config.AppClient, dest, theme string, ok bool) {
	raw := r.URL.Query().Get("oauth")
	if raw == "" {
		return config.AppClient{}, "", "", false
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return config.AppClient{}, "", "", false
	}
	c, ok, err := s.appClient(r.Context(), q.Get("client_id"))
	if err != nil || !ok || !c.MatchRedirectURI(q.Get("redirect_uri")) {
		return config.AppClient{}, "", "", false
	}
	return c, redirectDestination(q.Get("redirect_uri")), appUITheme(q.Get("ui_theme")), true
}

// redirectDestination is how the login page names where a sign-in goes: the
// web origin, "this computer" for a loopback app, or the app scheme.
func redirectDestination(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "https":
		return u.Host
	case "http":
		return "an app on this computer"
	}
	return u.Scheme + ":"
}

// whoamiApp adds an app token's sign-in to /v1/_me's auth block: the app,
// and the gate and methods the person signed in with.
func (s *Server) whoamiApp(ctx context.Context, out map[string]any) {
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok || p.OAuthClient == "" {
		return
	}
	out["app"] = p.OAuthClient
	out["gate"] = p.IssuedByGate
	if s.store == nil || p.OAuthFamily == "" {
		return
	}
	if fam, err := s.store.OAuthFamilyGet(ctx, p.OAuthFamily); err == nil {
		out["amr"] = fam.AMR
	}
}

// appTokenStands is the on-use half of a client's removal: an app's access
// token authenticates only while its client is registered and still serves
// the token's tenant. Fails closed on a store fault.
func (s *Server) appTokenStands(ctx context.Context, p auth.Principal) bool {
	if p.OAuthClient == "" {
		return true
	}
	c, ok, err := s.appClient(ctx, p.OAuthClient)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("auth: reading an app token's client failed (refusing)", "err", err)
		}
		return false
	}
	// An OIDC client gets no loomcycle API token (RFC ID part C): one a
	// client held before it became an OIDC client stops here too.
	return ok && c.ServesTenant(p.TenantID) && !c.OIDC
}
