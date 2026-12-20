package http

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/webui/i18n"
)

// oauthCredentialCallbacker completes an OAuth credential's code flow (RFC
// IM §3.3); *credential.OAuthManager in production.
type oauthCredentialCallbacker interface {
	ConnectCallback(ctx context.Context, state, code, asError string, by credential.OAuthCallbackPerson) (credential.OAuthCallbackResult, error)
}

// SetOAuthCredentialCallback wires the code flow's callback route to the
// OAuth credential manager. Nil: the route answers that this server does
// not connect accounts this way.
func (s *Server) SetOAuthCredentialCallback(c oauthCredentialCallbacker) {
	s.oauthCredCallback = c
}

// maxOAuthCallbackForm bounds the confirmation form's body: a state, a code
// and an error code, each far smaller.
const maxOAuthCallbackForm = 16 << 10

// The code flow's callback is two steps, so the grant is stored only from
// the browser of the person who started the connect (OAuth CSRF: else an
// attacker could start a connect and have a victim approve it, landing the
// victim's account in the attacker's credential, or the reverse).
//
// GET /v1/_oauth/credential/callback is where the authorization server
// sends the browser back. That redirect is a cross-site navigation, which
// carries no Web UI session cookie (SameSite=Strict), so the GET only shows
// a page with a form holding the state and code. Its POST is same-site and
// carries the session; the manager then checks that session's principal is
// the one who started the connect (credential/oauthcode.go). The connect is
// started by an API call that never touches the browser, so there is no
// browser-bound nonce to set at the start; the signed-in session is the
// binding.
//
// No bearer on either step. No page shows a token; the code and state reach
// only the form of the browser that already held them, never cached and
// with no Referer.

// handleOAuthCredentialCallback serves the GET: the confirmation page.
func (s *Server) handleOAuthCredentialCallback(w http.ResponseWriter, r *http.Request) {
	setOAuthPageHeaders(w)
	if s.oauthCredCallback == nil {
		oauthErrorPage(w, r, http.StatusNotFound, "oauthcred.failed.title", "oauthcred.off.body")
		return
	}
	q, ok := oauthCallbackParams(r.URL.Query())
	if !ok {
		oauthErrorPage(w, r, http.StatusBadRequest, "oauthcred.failed.title", "oauthcred.unknown.body")
		return
	}
	lang := i18n.Pick(r)
	title := i18n.T(lang, "oauthcred.confirm.title")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Language", string(lang))
	w.Header().Add("Vary", "Accept-Language, Cookie")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="%s"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">`+
		`<title>%s</title><style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#222}`+
		`h1{font-size:1.3rem}</style></head><body><h1>%s</h1><p>%s</p>`+
		`<form method="post" action="%s"><input type="hidden" name="state" value="%s"><input type="hidden" name="code" value="%s">`+
		`<input type="hidden" name="error" value="%s"><button type="submit">%s</button></form>`+
		`<p><a href="/ui/">%s</a></p></body></html>`,
		html.EscapeString(string(lang)), html.EscapeString(title), html.EscapeString(title),
		html.EscapeString(i18n.T(lang, "oauthcred.confirm.body")), credential.OAuthCallbackPath,
		html.EscapeString(q["state"]), html.EscapeString(q["code"]), html.EscapeString(q["error"]),
		html.EscapeString(i18n.T(lang, "oauthcred.confirm.button")), html.EscapeString(i18n.T(lang, "oauth.home")))
}

// handleOAuthCredentialCallbackPost serves the POST: completes the connect
// as the browser's signed-in Web UI session. No session (or another
// principal's) is passed on as such, and the manager refuses it.
func (s *Server) handleOAuthCredentialCallbackPost(w http.ResponseWriter, r *http.Request) {
	setOAuthPageHeaders(w)
	if s.oauthCredCallback == nil {
		oauthErrorPage(w, r, http.StatusNotFound, "oauthcred.failed.title", "oauthcred.off.body")
		return
	}
	// Only the confirmation page's own submission: a cross-site form POST
	// must not ride the browser's session, whatever its cookie's SameSite.
	// Refused before the manager, so the state is not spent and the
	// starter can still confirm. (A per-page token bound to the session
	// cannot be minted here: the GET that renders the form arrives by a
	// cross-site redirect, which carries no Strict session cookie.)
	if !sameOrigin(r) {
		oauthErrorPage(w, r, http.StatusForbidden, "oauthcred.failed.title", "oauthcred.unknown.body")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthCallbackForm)
	if err := r.ParseForm(); err != nil {
		oauthErrorPage(w, r, http.StatusBadRequest, "oauthcred.failed.title", "oauthcred.unknown.body")
		return
	}
	q, ok := oauthCallbackParams(r.PostForm)
	if !ok {
		oauthErrorPage(w, r, http.StatusBadRequest, "oauthcred.failed.title", "oauthcred.unknown.body")
		return
	}
	var by credential.OAuthCallbackPerson
	if id, ok := s.sessionIDFromCookie(r); ok {
		// A pending session (its user awaits approval) is no one yet.
		if p, ui, ok := s.sessionPrincipal(r, id); ok && ui.session != nil && !ui.pending {
			// A connection begun in a tenant entered as a guest is the
			// guest's (RFC IP P4).
			if p, ui = s.enterChosenTenant(r, id, p, ui); ui.refused == "" {
				by = credential.OAuthCallbackPerson{Tenant: p.TenantID, Subject: p.Subject}
			}
		}
	}
	res, err := s.oauthCredCallback.ConnectCallback(r.Context(), q["state"], q["code"], q["error"], by)
	if err != nil {
		var ce *credential.OAuthCallbackError
		reason := credential.OAuthRefusedStateUnknown
		if errors.As(err, &ce) {
			reason = ce.Reason
		}
		status, body := http.StatusBadRequest, "oauthcred.unknown.body"
		switch reason {
		case credential.OAuthRefusedStateExpired:
			body = "oauthcred.expired.body"
		case credential.OAuthRefusedAuthorization:
			body = "oauthcred.refused.body"
		case credential.OAuthRefusedSession:
			status, body = http.StatusForbidden, "oauthcred.session.body"
		case credential.OAuthRefusedExchange:
			status, body = http.StatusBadGateway, "oauthcred.exchange.body"
		}
		oauthErrorPage(w, r, status, "oauthcred.failed.title", body)
		return
	}
	// The Web UI's page that lists the credential shows "Connected as …".
	page := "/ui/credentials"
	if res.Scope == "user" {
		page = "/ui/my-credentials"
	}
	w.Header().Set("Location", page)
	w.WriteHeader(http.StatusSeeOther)
}

// oauthCallbackParams reads state, code and error, each at most once: a
// repeated parameter is not what an authorization server sends.
func oauthCallbackParams(v url.Values) (map[string]string, bool) {
	out := make(map[string]string, 3)
	for _, k := range []string{"state", "code", "error"} {
		if len(v[k]) > 1 {
			return nil, false
		}
		out[k] = v.Get(k)
	}
	return out, true
}
