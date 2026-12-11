package http

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/denn-gubsky/loomcycle/internal/clienttools"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// newLocalRequest is httptest.NewRequest as a local JSON client sends it: to
// a loopback host, and with Content-Type application/json when it carries a
// body (a test may Set another). httptest.NewRequest's default Host,
// example.com, is a foreign host to the open-mode guard, so a test of another
// route on an open-mode server builds its requests here.
func newLocalRequest(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.Host = "127.0.0.1:8787"
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

// guardCase is one request against the full Mux. refusedOpen says whether the
// open-mode guard must refuse it before any route runs; in token mode no case
// may be refused by the guard (the guard is open-mode only, ruling R1(a)).
type guardCase struct {
	name        string
	method      string
	path        string
	host        string
	headers     map[string]string
	body        string
	refusedOpen bool
}

func guardCases() []guardCase {
	runBody := `{"agent":"no-such-agent","prompt":"hi"}`
	return []guardCase{
		{
			// The review's confirmed path: a rebound name, a foreign page, no
			// Content-Type. Today it reaches handleRuns ("unknown agent").
			name: "foreign host and cross-site page", method: "POST", path: "/v1/runs", host: "evil.example:8787",
			headers: map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"},
			body:    runBody, refusedOpen: true,
		},
		{
			name: "foreign host alone (DNS rebinding)", method: "POST", path: "/v1/runs", host: "evil.example:8787",
			headers: map[string]string{"Content-Type": "application/json"},
			body:    runBody, refusedOpen: true,
		},
		{
			name: "foreign host on a read (DNS rebinding)", method: "GET", path: "/v1/_routing", host: "rebind.evil.example",
			refusedOpen: true,
		},
		{
			name: "loopback host, cross-site page", method: "POST", path: "/v1/runs", host: "127.0.0.1:8787",
			headers: map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site", "Content-Type": "application/json"},
			body:    runBody, refusedOpen: true,
		},
		{
			name: "loopback host, foreign Origin with no Sec-Fetch-Site", method: "POST", path: "/v1/runs", host: "127.0.0.1:8787",
			headers: map[string]string{"Origin": "https://evil.example", "Content-Type": "application/json"},
			body:    runBody, refusedOpen: true,
		},
		{
			name: "opaque origin (sandboxed page)", method: "POST", path: "/v1/runs", host: "127.0.0.1:8787",
			headers: map[string]string{"Origin": "null", "Content-Type": "application/json"},
			body:    runBody, refusedOpen: true,
		},
		{
			name: "same-site but not same-origin", method: "POST", path: "/v1/runs", host: "localhost:8787",
			headers: map[string]string{"Sec-Fetch-Site": "same-site", "Content-Type": "application/json"},
			body:    runBody, refusedOpen: true,
		},
		{
			name: "no Content-Type on a JSON write", method: "POST", path: "/v1/runs", host: "127.0.0.1:8787",
			body: runBody, refusedOpen: true,
		},
		{
			name: "text/plain to the token mint", method: "POST", path: "/v1/_operatortokendef", host: "127.0.0.1:8787",
			headers: map[string]string{"Content-Type": "text/plain"},
			body:    `{"op":"list"}`, refusedOpen: true,
		},
		{
			name: "client-tools upgrade from a foreign page", method: "GET", path: "/v1/client-tools", host: "127.0.0.1:8787",
			headers: map[string]string{
				"Origin": "https://evil.example", "Connection": "Upgrade", "Upgrade": "websocket",
				"Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==",
			},
			refusedOpen: true,
		},
		{
			name: "Web UI request (same origin)", method: "POST", path: "/v1/runs", host: "localhost:8787",
			headers: map[string]string{"Origin": "http://localhost:8787", "Sec-Fetch-Site": "same-origin", "Content-Type": "application/json"},
			body:    runBody,
		},
		{
			name: "curl-shaped request", method: "POST", path: "/v1/runs", host: "127.0.0.1:8787",
			headers: map[string]string{"Content-Type": "application/json; charset=utf-8"},
			body:    runBody,
		},
		{
			name: "IPv6 loopback", method: "POST", path: "/v1/runs", host: "[::1]:8787",
			headers: map[string]string{"Content-Type": "application/json"},
			body:    runBody,
		},
		{
			name: "address-bar navigation", method: "GET", path: "/v1/_routing", host: "localhost:8787",
			headers: map[string]string{"Sec-Fetch-Site": "none"},
		},
		{
			name: "cross-site read stays a read", method: "GET", path: "/v1/_routing", host: "127.0.0.1:8787",
			headers: map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"},
		},
		{
			name: "bodyless write needs no Content-Type", method: "POST", path: "/v1/_pause", host: "127.0.0.1:8787",
		},
		{
			name: "multipart upload route keeps its own type", method: "POST", path: "/v1/audio/transcriptions", host: "127.0.0.1:8787",
			headers: map[string]string{"Content-Type": "multipart/form-data; boundary=x"},
			body:    "--x--\r\n",
		},
		{
			name: "public URL host", method: "POST", path: "/v1/runs", host: "loomcycle.home.test",
			headers: map[string]string{"Content-Type": "application/json"},
			body:    runBody,
		},
	}
}

// guardRefused reports whether the response is the open-mode guard's refusal.
func guardRefused(rec *httptest.ResponseRecorder) bool {
	return strings.Contains(rec.Body.String(), "open_mode_cross_site")
}

func serveGuardCase(t *testing.T, s *Server, c guardCase, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(c.method, "http://placeholder"+c.path, strings.NewReader(c.body))
	if c.body == "" {
		req.ContentLength = 0
		req.Body = http.NoBody
	}
	req.Host = c.host
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	s.Mux().ServeHTTP(rec, req)
	return rec
}

// TestOpenModeGuard_RefusesCrossSiteAndForeignHostBeforeTheRoute pins ruling
// R1(a) (A-6, C-8): with no credential configured, a request a web page in the
// owner's browser could send — a foreign Host (DNS rebinding), a cross-site or
// opaque Origin on a write or a WebSocket upgrade, a write with no JSON
// Content-Type — is refused before any route runs, while the Web UI and a
// curl-shaped call still pass.
func TestOpenModeGuard_RefusesCrossSiteAndForeignHostBeforeTheRoute(t *testing.T) {
	s, _ := tokenAuthServer(t, "")
	cfg := s.cfg()
	cfg.Env.ListenAddr = "127.0.0.1:8787"
	cfg.Env.PublicURL = "https://loomcycle.home.test"
	for _, c := range guardCases() {
		t.Run(c.name, func(t *testing.T) {
			rec := serveGuardCase(t, s, c, "")
			if got := guardRefused(rec); got != c.refusedOpen {
				t.Fatalf("open mode: refused=%v, want %v (status %d, body %q)", got, c.refusedOpen, rec.Code, rec.Body.String())
			}
			if c.refusedOpen && rec.Code != http.StatusForbidden && rec.Code != http.StatusMisdirectedRequest && rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("open mode: refusal status %d, want 403, 421 or 415", rec.Code)
			}
		})
	}
}

// TestOpenModeGuard_TokenModeIsUnchanged: with a credential the guard never
// answers; every request reaches the bearer check exactly as before.
func TestOpenModeGuard_TokenModeIsUnchanged(t *testing.T) {
	const legacy = "legacy-secret-for-the-guard-test-0123456789"
	s, _ := tokenAuthServer(t, legacy)
	for _, c := range guardCases() {
		t.Run(c.name, func(t *testing.T) {
			for _, bearer := range []string{"", legacy} {
				rec := serveGuardCase(t, s, c, bearer)
				if guardRefused(rec) {
					t.Fatalf("token mode (bearer set=%v): the guard answered (status %d, body %q)", bearer != "", rec.Code, rec.Body.String())
				}
			}
		})
	}
}

// TestOpenModeGuard_ListenHostIsAllowed: an owner who binds a LAN address with
// LOOMCYCLE_ALLOW_OPEN_MODE reaches the server by that address.
func TestOpenModeGuard_ListenHostIsAllowed(t *testing.T) {
	s, _ := tokenAuthServer(t, "")
	s.cfg().Env.ListenAddr = "192.168.1.20:8787"
	c := guardCase{
		method: "POST", path: "/v1/runs", host: "192.168.1.20:8787",
		headers: map[string]string{"Content-Type": "application/json"},
		body:    `{"agent":"no-such-agent","prompt":"hi"}`,
	}
	if rec := serveGuardCase(t, s, c, ""); guardRefused(rec) {
		t.Fatalf("the listen address's host was refused: %d %q", rec.Code, rec.Body.String())
	}
	c.host = "192.168.1.21:8787"
	if rec := serveGuardCase(t, s, c, ""); !guardRefused(rec) {
		t.Fatalf("another LAN host was not refused: %d %q", rec.Code, rec.Body.String())
	}
}

// TestOpenModeGuard_ContentTypeExemptionsAreRegisteredRoutes keeps the list of
// routes that take a non-JSON body honest: every entry is a route some file
// registers, so a renamed route cannot leave a dead exemption behind.
func TestOpenModeGuard_ContentTypeExemptionsAreRegisteredRoutes(t *testing.T) {
	var src strings.Builder
	for _, dir := range []string{".", "../webhook"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			src.Write(b)
		}
	}
	for pattern := range openModeNonJSONRoutes {
		if !strings.Contains(src.String(), `"`+pattern+`"`) {
			t.Errorf("exempt pattern %q is registered nowhere", pattern)
		}
	}
}

// TestHandleClientTools_OpenModeKeepsTheOriginCheck: with no principal (open
// mode) the socket keeps the library's same-origin check, so a foreign page
// cannot register as the owner's client-tool host even past the guard.
func TestHandleClientTools_OpenModeKeepsTheOriginCheck(t *testing.T) {
	srv := &Server{}
	srv.cfgHolder = config.NewHolder(&config.Config{})
	srv.clientTools = clienttools.NewRegistry(0)
	ts := httptest.NewServer(http.HandlerFunc(srv.handleClientTools))
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, wsURL(ts.URL), &websocket.DialOptions{
		Subprotocols: []string{clientToolSubprotocol},
		HTTPHeader:   http.Header{"Origin": []string{"https://evil.example"}},
	})
	if err == nil {
		c.CloseNow()
		t.Fatal("an unauthenticated cross-origin handshake was accepted")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("want 403 from the handshake, got resp=%v err=%v", resp, err)
	}
}
