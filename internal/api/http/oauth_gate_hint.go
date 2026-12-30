package http

// oauth_gate_hint.go — an app sign-in that goes straight to an identity
// provider: GET /v1/_oauth/authorize?…&gate=<name>.
//
// Without a session, authorize normally sends the person to loomcycle's login
// page. With a gate hint naming an OIDC or OAuth gate the client allows, it
// starts that gate's login itself (login cookie + state row, as
// /v1/_auth/login/{gate} does), and the gate's callback issues the app's code:
// the person sees the provider and the app, never loomcycle's pages.
//
// The trust is the same as authorize's own:
//   - everything authorize validates (client, registered redirect URI, PKCE,
//     state, both throttles) is validated before the gate starts;
//   - the app request (client id, the redirect URI rebuilt from the client's
//     registration, the challenge, the app's state) waits in the server-side
//     state row, bound to the browser's login cookie (takeLoginState), so a
//     code is only ever issued in the browser that started the sign-in;
//   - at the callback the client is resolved again and the stored redirect
//     URI checked against its registration once more: a client retired or
//     changed meanwhile gets nothing, not even an error redirect;
//   - the code itself comes from issueAppCode, which authorize uses too.
//
// A hint that names no such gate, or one the client does not allow, is
// ignored: the request goes to the login page as it would without one.

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// appHintGate is the gate a hint may start: an OIDC or OAuth gate. An
// external gate's callback is not a provider code flow, and a password,
// passkey or token gate has no provider to send the person to.
func (s *Server) appHintGate(name string) (redirectGate, config.AuthGate, bool) {
	if g, cfg, ok := s.oidcGateNamed(name); ok {
		return g, cfg, true
	}
	if g, cfg, ok := s.oauthGateNamed(name); ok {
		return g, cfg, true
	}
	return nil, config.AuthGate{}, false
}

// startAppGateLogin starts the hinted gate's login for a validated app
// request, and reports whether it answered. False — nothing written — for
// no hint, a gate that is not a redirect gate, or one the client does not
// allow: the caller then goes on as if there were no hint.
func (s *Server) startAppGateLogin(w http.ResponseWriter, r *http.Request, req appCodeRequest, hint string) bool {
	if hint == "" || !req.client.GateAllowed(hint) {
		return false
	}
	gate, cfg, ok := s.appHintGate(hint)
	if !ok {
		return false
	}
	// An operator's misconfiguration the app cannot act on: loomcycle's page,
	// as /v1/_auth/login/{gate} answers.
	if s.sessionRefusal(r) != "" {
		loginRedirect(w, r, hint, "insecure_transport", r.URL.RawQuery)
		return true
	}
	// A start that cannot go ahead goes back to the app (its redirect URI is
	// validated by now), not to a login page that has lost the app request.
	if !s.loginStartAllowed(r.Context(), r) {
		s.oauthRedirectError(w, r, req.client, req.redirectURI, req.state, "temporarily_unavailable", "")
		return true
	}
	u, err := s.beginRedirectLogin(w, r, cfg, gate, loginStart{purpose: store.LoginPurposeApp, app: req, prompt: req.prompt})
	if err != nil {
		slog.Error("oauth: starting an app's gate sign-in failed", "gate", hint, "client", req.client.ID, "err", err)
		s.oauthRedirectError(w, r, req.client, req.redirectURI, req.state, "temporarily_unavailable", "")
		return true
	}
	// #nosec G710 -- u is the configured gate's own authorization URL (operator config), not request input
	http.Redirect(w, r, u, http.StatusSeeOther)
	return true
}

// completeAppLogin finishes a gate-hinted app sign-in once the provider has
// verified the person: provision, start the Web UI session as any gate login
// does, then issue the app's code bound to that session. Every refusal after
// this point goes back to the app (appLoginBack), except the tenant one,
// which issueAppCode keeps on loomcycle's page.
func (s *Server) completeAppLogin(w http.ResponseWriter, r *http.Request, cfg config.AuthGate, row store.AuthLoginStateRow,
	a authgate.Assertion, source string) {
	setOAuthPageHeaders(w)
	out, err := s.provisionOrRefuse(r.Context(), cfg, a, source)
	if err != nil {
		// A refused identity, an unknown person under provision: known and a
		// disabled user are all access_denied, with no more detail than
		// authorize gives an app.
		appCode := "access_denied"
		if !errors.Is(err, errIdentityRefused) && !errors.Is(err, errUserDisabled) {
			slog.Error("auth: provisioning a sign-in failed", "gate", cfg.Name, "err", err)
			appCode = "temporarily_unavailable"
		}
		s.appLoginBack(w, r, row, appCode)
		return
	}
	id, err := s.establishSessionID(w, r, sessionIdentity{TenantID: out.TenantID, Subject: out.Subject, Gate: cfg.Name,
		AMR: a.AMR, AuthTime: a.AuthTime, LandedBy: out.LandedBy})
	if err != nil {
		appCode := "access_denied" // the tenant's gate policy (audited by establishSessionID)
		if !errors.Is(err, errTenantGatePolicy) {
			slog.Error("auth: creating a Web UI session failed", "gate", cfg.Name, "err", err)
			appCode = "temporarily_unavailable"
		}
		s.appLoginBack(w, r, row, appCode)
		return
	}
	req, ok := s.appLoginRequest(w, r, row)
	if !ok {
		return
	}
	// The session as authorize would see it on its next request: the same
	// principal, pending flag and restrictions.
	p, ui, ok := s.sessionPrincipal(r, id)
	if !ok || ui.session == nil {
		s.oauthRedirectError(w, r, req.client, req.redirectURI, req.state, "server_error", "")
		return
	}
	s.issueAppCode(w, r, req, p, ui)
}

// appLoginRequest is an app row's request, checked again now: the client is
// resolved by id (it may have been retired or changed since the sign-in
// started) and the stored redirect URI must still be one it registered. When
// either fails it writes loomcycle's own page, never a redirect to the app,
// and reports false.
func (s *Server) appLoginRequest(w http.ResponseWriter, r *http.Request, row store.AuthLoginStateRow) (appCodeRequest, bool) {
	setOAuthPageHeaders(w)
	client, ok, err := s.appClient(r.Context(), row.AppClientID)
	if err != nil {
		slog.Error("oauth: reading the client failed", "err", err)
		oauthErrorPage(w, r, http.StatusServiceUnavailable, "oauth.unavailable.title", "oauth.unavailable.retry")
		return appCodeRequest{}, false
	}
	if !ok {
		oauthErrorPage(w, r, http.StatusBadRequest, "oauth.unknown.title", "oauth.unknown.body")
		return appCodeRequest{}, false
	}
	redirectURI, ok := client.RegisteredRedirectURI(row.AppRedirectURI)
	if !ok {
		s.recordAuthEvent(audit.Event{Action: "oauth_refused", AuthClient: client.ID, AuthGate: row.Gate, AuthReason: "redirect_uri",
			SourceAddr: s.clientSource(r)})
		oauthErrorPage(w, r, http.StatusBadRequest, "oauth.invalid.title", "oauth.invalid.redirect", "label", client.Label)
		return appCodeRequest{}, false
	}
	return appCodeRequest{client: client, redirectURI: redirectURI, challenge: row.AppCodeChallenge, state: row.AppState}, true
}

// appLoginBack sends a failed app sign-in back to the app as an RFC 6749
// §4.1.2.1 error, when its request still stands (appLoginRequest).
func (s *Server) appLoginBack(w http.ResponseWriter, r *http.Request, row store.AuthLoginStateRow, code string) {
	req, ok := s.appLoginRequest(w, r, row)
	if !ok {
		return
	}
	s.oauthRedirectError(w, r, req.client, req.redirectURI, req.state, code, "")
}
