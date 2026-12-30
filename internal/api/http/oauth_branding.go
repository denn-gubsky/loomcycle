package http

// oauth_branding.go — an app client's sign-in branding on loomcycle's own
// pages (the login page of an app sign-in, and the invite and reset pages a
// link names an app on): its label, a logo, and an accent or colours per theme.
// Only a client declared in config carries them (config.AppBranding); a
// ClientDef shows its label. Nothing here changes what a page does: the
// pages still post the same forms to the same routes.

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// appLogoPolicy keeps a logo from acting as a document when it is opened on
// its own: an SVG runs no script and loads nothing but what it carries inline
// (as fluidPicturePolicy).
const appLogoPolicy = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:; frame-ancestors 'none'"

// appLogoPath is the same-origin path a page loads a client's logo from.
func appLogoPath(id string) string {
	return "/v1/_oauth/clients/" + url.PathEscape(id) + "/logo"
}

// appBrandingWire is a client's logo URL and accent as a page receives them,
// "" for what it does not have.
func appBrandingWire(c config.AppClient) (logoURL, accent string) {
	if c.FromConfig() && c.Branding.HasLogo() {
		logoURL = appLogoPath(c.ID)
	}
	if c.FromConfig() {
		accent = c.Branding.Accent
	}
	return logoURL, accent
}

// linkApp is the public branding an invite or reset page shows for the app
// its link names, nil when the id names no client that serves the link's
// tenant. A page never fails over it: a read fault is no branding.
func (s *Server) linkApp(ctx context.Context, id, tenant string) map[string]any {
	if id == "" {
		return nil
	}
	c, ok, err := s.appClient(ctx, id)
	if err != nil || !ok || !c.ServesTenant(tenant) {
		return nil
	}
	out := map[string]any{"label": c.Label}
	logoURL, accent := appBrandingWire(c)
	if logoURL != "" {
		out["logo_url"] = logoURL
	}
	if accent != "" {
		out["accent"] = accent
	}
	if colors := appColors(c); colors != nil {
		out["colors"] = colors
	}
	return out
}

// appColors is a client's colours per theme as a page receives them, nil for a
// runtime client and one without any.
func appColors(c config.AppClient) *config.AppColors {
	if !c.FromConfig() {
		return nil
	}
	return c.Branding.Colors()
}

// appUITheme reads the theme an app names for loomcycle's own pages
// (ui_theme on authorize): "light" or "dark", "" for anything else. It only
// picks one of loomcycle's two themes, so any client may name it.
func appUITheme(v string) string {
	if v == "light" || v == "dark" {
		return v
	}
	return ""
}

// appRequestOf is the authorize query inside a return path that is
// loomcycle's login page for an app sign-in (/ui/login?oauth=…), "" for any
// other. A refused sign-in hands it back to the login page, which else would
// not know the app any more.
func appRequestOf(returnTo string) string {
	if len(returnTo) > loginReturnToMax {
		return ""
	}
	u, err := url.Parse(returnTo)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Path != "/ui/login" {
		return ""
	}
	return u.Query().Get("oauth")
}

// linkAppAllowed reports whether an invite or reset for tenant may name the
// app id (empty: no app): the client exists and signs in that tenant's
// people. One answer for unknown and another tenant's, so the refusal is no
// oracle for another tenant's clients. err is a store fault.
func (s *Server) linkAppAllowed(ctx context.Context, id, tenant string) (bool, error) {
	if id == "" {
		return true, nil
	}
	c, ok, err := s.appClient(ctx, id)
	if err != nil {
		return false, err
	}
	return ok && c.ServesTenant(tenant), nil
}

// linkURL is an invite or reset link: the page path, the app (when named) in
// the query, and the code in the fragment, which never reaches a server log.
func linkURL(publicURL, page, app, code string) string {
	u := publicURL + page
	if app != "" {
		u += "?app=" + url.QueryEscape(app)
	}
	return u + "#" + code
}

// checkLinkApp refuses an invite or reset naming an app that may not brand
// it (400 invalid_app); false when it wrote the refusal.
func (s *Server) checkLinkApp(w http.ResponseWriter, ctx context.Context, id, tenant string) bool {
	ok, err := s.linkAppAllowed(ctx, id, tenant)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "could not read the app client")
		return false
	}
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid_app", "app must be the id of an app client that serves this tenant")
		return false
	}
	return true
}

// oauthPublicRoutes registers the app sign-in's public reads: the
// authorization server metadata and a config client's logo for the sign-in
// pages' <img> (public bytes the operator put in the config).
func (s *Server) oauthPublicRoutes(mux *http.ServeMux) {
	mux.Handle("GET /.well-known/oauth-authorization-server", recoveryMiddleware(http.HandlerFunc(s.handleOAuthMetadata)))
	mux.Handle("GET /v1/_oauth/clients/{id}/logo", recoveryMiddleware(http.HandlerFunc(s.handleOAuthClientLogo)))
	// RFC ID part C: OpenID Connect for clients declared oidc: true. The
	// discovery document and the JWKS are public; userinfo is authenticated
	// by the OIDC access token itself, never a loomcycle bearer.
	s.oidcPublicRoutes(mux)
	mux.Handle("GET /v1/_oauth/userinfo", s.signIn(s.handleOIDCUserinfo))
	// RFC IM: an OAuth credential's code flow returns here from the
	// authorization server (GET, a confirmation page) and completes from
	// that page (POST). No bearer: the one-time state binds it to the
	// credential, the Web UI session to the person who started it.
	mux.Handle("GET /v1/_oauth/credential/callback", s.signIn(s.handleOAuthCredentialCallback))
	mux.Handle("POST /v1/_oauth/credential/callback", s.signIn(s.handleOAuthCredentialCallbackPost))
}

// handleOAuthClientLogo serves GET /v1/_oauth/clients/{id}/logo: a config
// client's logo, unauthenticated, for the sign-in pages' <img>. 404 for a
// client with no logo, a runtime client and an unknown id alike.
func (s *Server) handleOAuthClientLogo(w http.ResponseWriter, r *http.Request) {
	c, ok := s.cfg().ResolvedAuth.Client(r.PathValue("id"))
	if !ok || !c.Branding.HasLogo() {
		writeJSONError(w, http.StatusNotFound, "not_found", "no logo")
		return
	}
	h := w.Header()
	h.Set("Content-Type", c.Branding.LogoType)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", appLogoPolicy)
	h.Set("Cache-Control", "public, max-age=300")
	h.Set("ETag", c.Branding.LogoETag)
	// ServeContent answers If-None-Match (304) and HEAD from the ETag.
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(c.Branding.Logo))
}
