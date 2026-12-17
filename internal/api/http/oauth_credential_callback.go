package http

import (
	"context"
	"errors"
	"net/http"

	"github.com/denn-gubsky/loomcycle/internal/credential"
)

// oauthCredentialCallbacker completes an OAuth credential's code flow (RFC
// IM §3.3); *credential.OAuthManager in production.
type oauthCredentialCallbacker interface {
	ConnectCallback(ctx context.Context, state, code, asError string) (credential.OAuthCallbackResult, error)
}

// SetOAuthCredentialCallback wires the code flow's callback route to the
// OAuth credential manager. Nil: the route answers that this server does
// not connect accounts this way.
func (s *Server) SetOAuthCredentialCallback(c oauthCredentialCallbacker) {
	s.oauthCredCallback = c
}

// handleOAuthCredentialCallback serves GET /v1/_oauth/credential/callback,
// where an authorization server sends the owner's browser back with a code
// (or an error) and the state an OAuth credential's code flow started with.
// No bearer: a browser redirect carries none. The state alone binds the
// request to the one credential waiting for it (credential/oauthcode.go);
// an unknown, spent or expired state writes nothing. The answer never shows
// the code, the state or a token, is never cached and sends no Referer, so
// the code in this URL reaches no other page.
func (s *Server) handleOAuthCredentialCallback(w http.ResponseWriter, r *http.Request) {
	setOAuthPageHeaders(w)
	if s.oauthCredCallback == nil {
		oauthErrorPage(w, r, http.StatusNotFound, "oauthcred.failed.title", "oauthcred.off.body")
		return
	}
	q := r.URL.Query()
	// One value of each: a repeated parameter is not a redirect an
	// authorization server sends.
	for _, k := range []string{"state", "code", "error"} {
		if len(q[k]) > 1 {
			oauthErrorPage(w, r, http.StatusBadRequest, "oauthcred.failed.title", "oauthcred.unknown.body")
			return
		}
	}
	res, err := s.oauthCredCallback.ConnectCallback(r.Context(), q.Get("state"), q.Get("code"), q.Get("error"))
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
