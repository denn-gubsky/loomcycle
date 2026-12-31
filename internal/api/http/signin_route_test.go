package http

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authguard"
)

// publicRoutes are the routes served without a principal that are not served
// through signIn, each with why.
var publicRoutes = map[string]string{
	"/healthz":                                    "no credential",
	"GET /readyz":                                 "no credential",
	"GET /metrics":                                "the metrics listener",
	"GET /ui":                                     "public files",
	"GET /ui/":                                    "public files",
	"POST /ui/session":                            "a bearer: handleUILogin asks the guard, which holds its refusals",
	"POST /v1/_auth/logout":                       "ends a session",
	"POST /v1/_auth/device":                       "starts a device login; takes no secret",
	"GET /v1/_auth/login/{gate}":                  "starts a sign-in; takes no secret",
	"POST /v1/_auth/passkey/{gate}/begin":         "starts a sign-in; takes no secret",
	"GET /v1/_oauth/authorize":                    "starts a sign-in; takes no secret",
	"OPTIONS /v1/_oauth/token":                    "a CORS preflight",
	"OPTIONS /v1/_oauth/revoke":                   "a CORS preflight",
	"GET /.well-known/oauth-authorization-server": "public metadata",
	"GET /.well-known/openid-configuration":       "public metadata",
	"GET /v1/_oauth/jwks":                         "public keys",
	"GET /v1/_oauth/ml-dsa-65/.well-known/openid-configuration": "public metadata",
	"GET /v1/_oauth/ml-dsa-65/jwks":                             "public keys",
	"GET /v1/_oauth/clients/{id}/logo":                          "a public picture",
	"GET /v1/config":                                            "public or through authMiddleware",
	"GET /v1/openapi.yaml":                                      "public contract",
	"GET /v1/openapi.json":                                      "public contract",
	"GET /v1/docs":                                              "public contract",
	"GET /v1/docs/{file}":                                       "public contract",
	"GET /v1/fluid/component-host":                              "a public page",
}

var routeRe = regexp.MustCompile(`mux\.Handle(?:Func)?\("([^"]+)",(.*)`)

// Every route without a principal is a sign-in served through signIn, or says
// why it is not: a sign-in added beside them would answer its refusals at once.
func TestSignInRoutes_EveryPublicRouteIsPlaced(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	signIns, seen := 0, map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range routeRe.FindAllStringSubmatch(string(src), -1) {
			route, handler := m[1], m[2]
			switch {
			case strings.Contains(handler, "s.signIn("):
				signIns++
			case strings.Contains(handler, "s.authMiddleware("):
			case publicRoutes[route] != "":
				seen[route] = true
			default:
				t.Errorf("%s (%s) has no principal and is in neither list: serve it through signIn, or say in publicRoutes why not", route, f)
			}
		}
	}
	if signIns < 15 {
		t.Errorf("%d routes are served through signIn, want at least 15", signIns)
	}
	for route := range publicRoutes {
		if !seen[route] {
			t.Errorf("%s is no longer a public route: remove it from publicRoutes", route)
		}
	}
}

func TestSignIn_ARefusalIsHeldAndAnAcceptedOneIsNot(t *testing.T) {
	s := &Server{}
	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
		held bool
	}{
		{"wrong password", func(w http.ResponseWriter, _ *http.Request) {
			writeJSONError(w, http.StatusUnauthorized, "invalid_credentials", "invalid credentials")
		}, true},
		{"paused", func(w http.ResponseWriter, _ *http.Request) {
			writeJSONError(w, http.StatusTooManyRequests, "too_many_attempts", "wait")
		}, true},
		{"back to the login page", func(w http.ResponseWriter, r *http.Request) { loginRedirect(w, r, "g", "login_failed", "") }, true},
		{"signed in", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }, false},
		{"signed in, on to the app", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/ui/?q=error", http.StatusSeeOther)
		}, false},
		{"body without a status", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) }, false},
		{"our fault", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			s.signIn(tc.h).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
			took := time.Since(start)
			if tc.held && took < authguard.MinRefusal {
				t.Errorf("refused after %v, want at least %v", took, authguard.MinRefusal)
			}
			if !tc.held && took >= authguard.MinRefusal && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
				t.Errorf("answered after %v: an accepted sign-in must not wait", took)
			}
		})
	}
}

// A POST anyone may send is answered though its body never arrives, whether
// its handler reads the body or not: a sender that stalls must not hold a
// connection (the server has no ReadTimeout).
func TestPublicPosts_AStalledBodyIsCutOff(t *testing.T) {
	f := newGateFixture(t)
	f.srv.bodyReadTimeout = 200 * time.Millisecond
	srv := httptest.NewServer(f.srv.Mux())
	t.Cleanup(srv.Close)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range routeRe.FindAllStringSubmatch(string(src), -1) {
			path, post := strings.CutPrefix(m[1], "POST ")
			if !post || strings.Contains(m[2], "s.authMiddleware(") {
				continue
			}
			n++
			t.Run(path, func(t *testing.T) {
				t.Parallel()
				conn, err := net.Dial("tcp", srv.Listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nSec-Fetch-Site: same-origin\r\n%s: 1\r\n"+
					"Content-Type: application/x-www-form-urlencoded\r\nContent-Length: 1000\r\n\r\na=",
					strings.ReplaceAll(path, "{gate}", "local"), uiRequestHeader)
				// A safety net, not a measurement.
				_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				if err != nil {
					t.Fatalf("no answer while the body is outstanding: %v", err)
				}
				resp.Body.Close()
			})
		}
	}
	if n < 15 {
		t.Errorf("%d public POST routes found, want at least 15", n)
	}
}
