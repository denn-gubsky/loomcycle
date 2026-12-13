package http

import (
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// The open-mode request guard (ruling R1(a) of the 2026-12-06 re-grade; A-6,
// C-8). With no credential configured the server authenticates nobody, and a
// loopback server is reachable from any web page in the owner's browser: a
// page can POST to it (a "simple" request needs no preflight), and with DNS
// rebinding a page on a name the attacker controls becomes same-origin with
// it and can read every answer. In open mode only, this guard refuses what a
// browser sends on another site's behalf:
//
//   - a Host that is not a loopback literal, localhost, the listen address's
//     host or LOOMCYCLE_PUBLIC_URL's host (DNS rebinding);
//   - a write or a WebSocket upgrade whose Sec-Fetch-Site is present and not
//     same-origin/none, or whose Origin is present and is not the Host
//     (Origin: null, a sandboxed page's, included);
//   - a write to /v1/* that carries a body without Content-Type
//     application/json (a page can send no type, text/plain, a form or
//     multipart without a preflight, never application/json), except on the
//     routes whose body is not JSON by design (openModeNonJSONRoutes).
//
// A server with a credential is untouched: a bearer is not ambient, and the
// Web UI cookie is SameSite=Strict and CSRF-checked (uiCSRFRefusal).
//
// Every check is a header comparison, and the open-mode question (which may
// count admin tokens in the store) is asked only when one would refuse, so a
// request that passes costs nothing extra. authConfigured fails closed: a
// store fault reads as "auth on", the guard stands aside, and authMiddleware
// then demands a bearer.

// openModeGuardCode is the error code of every refusal; the message names the
// fix.
const openModeGuardCode = "open_mode_cross_site"

const openModeFix = "; this server has no credential (open mode), so only local, same-origin requests are served. Set LOOMCYCLE_AUTH_TOKEN to use it from elsewhere"

// openModeNonJSONRoutes are the write routes under /v1 whose body is not JSON
// by design. They keep their own Content-Type rules; the Host and Origin
// checks still apply to them. Keyed by the registered pattern, as
// http.ServeMux reports it. TestOpenModeGuard_ContentTypeExemptionsAreRegisteredRoutes
// keeps each entry a real route.
var openModeNonJSONRoutes = map[string]bool{
	"POST /v1/audio/transcriptions":                   true, // multipart/form-data
	"PUT /v1/runs/{run_id}/inbox/{name}":              true, // the file's own bytes
	"POST /v1/_oauth/token":                           true, // RFC 6749: form-encoded
	"POST /v1/_oauth/revoke":                          true, // RFC 7009: form-encoded
	"POST /v1/_auth/device":                           true, // RFC 8628: form-encoded
	"POST /v1/_auth/device/token":                     true, // RFC 8628: form-encoded
	"POST /v1/_auth/complete/{gate}":                  true, // an identity provider's form post
	"POST /v1/_webhooks/{name}":                       true, // the sender's own type, HMAC-checked
	"POST /v1/_webhooks/{tenant}/{name}":              true,
	"POST /v1/_teams/{team}/webhooks/{name}":          true,
	"POST /v1/_teams/{tenant}/{team}/webhooks/{name}": true,
	"/v1/workspaces/exposures/{id}/{path...}":         true, // a workspace program's own requests
}

// openModeGuard wraps next with the guard. routes is the route table, asked
// for the matched pattern of a write without a JSON body.
func (s *Server) openModeGuard(routes *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, msg := s.openModeRefusal(routes, r)
		if status != 0 && !s.authConfigured(r.Context()) {
			writeJSONError(w, status, openModeGuardCode, msg+openModeFix)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// openModeRefusal is the refusal the guard would give r in open mode, or 0.
func (s *Server) openModeRefusal(routes *http.ServeMux, r *http.Request) (int, string) {
	if !s.openModeHostAllowed(r.Host) {
		return http.StatusMisdirectedRequest, "the request names a host this server does not answer for"
	}
	write := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
	// A browser opens a WebSocket with a GET from any page, and the socket
	// then carries writes, so an upgrade is held to the Origin check too.
	if !write && !isWebSocketUpgrade(r) {
		return 0, ""
	}
	if !sameOriginRequest(r) {
		return http.StatusForbidden, "a write from another site is refused"
	}
	if write && strings.HasPrefix(r.URL.Path, "/v1/") && requestHasBody(r) && !isJSONContentType(r.Header.Get("Content-Type")) {
		if _, pattern := routes.Handler(r); !openModeNonJSONRoutes[pattern] {
			return http.StatusUnsupportedMediaType, "a write must send Content-Type: application/json"
		}
	}
	return 0, ""
}

// openModeHostAllowed reports whether hostport (a request's Host) names this
// server: a loopback literal, localhost, the listen address's host or the
// public URL's host. The port is not compared.
func (s *Server) openModeHostAllowed(hostport string) bool {
	host := strings.ToLower(hostOnly(hostport))
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	cfg := s.cfg()
	if cfg == nil {
		return false
	}
	if lh := strings.ToLower(hostOnly(cfg.Env.ListenAddr)); lh != "" && lh == host {
		return true
	}
	if u, err := url.Parse(strings.TrimSpace(cfg.Env.PublicURL)); err == nil && u.Host != "" {
		return strings.ToLower(u.Hostname()) == host
	}
	return false
}

// hostOnly strips the port and IPv6 brackets from a host[:port].
func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
}

// sameOriginRequest reports whether a browser, if one sent r, sent it from
// this server's own pages. A request with neither header (curl, a script, a
// server-to-server call) is not a browser's cross-site request and passes.
func sameOriginRequest(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) > 1 {
		return false
	}
	u, err := url.Parse(origins[0])
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false // "null" and every opaque origin
	}
	return strings.EqualFold(withoutDefaultPort(u.Scheme, u.Host), withoutDefaultPort(u.Scheme, r.Host))
}

// withoutDefaultPort drops the scheme's default port, which a browser leaves
// out of Origin but a client may keep in Host.
func withoutDefaultPort(scheme, hostport string) string {
	if (scheme == "http" && strings.HasSuffix(hostport, ":80")) || (scheme == "https" && strings.HasSuffix(hostport, ":443")) {
		return hostport[:strings.LastIndexByte(hostport, ':')]
	}
	return hostport
}

// requestHasBody reports whether r carries a body: a declared length above
// zero, or an unknown one (chunked).
func requestHasBody(r *http.Request) bool {
	return r.ContentLength != 0 && r.Body != nil && r.Body != http.NoBody
}

// isJSONContentType reports whether ct is application/json, parameters aside.
func isJSONContentType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && mt == "application/json"
}
