package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
)

// What Mux serves is counted: a handler that panicked into a 500, and a
// refusal by a guard that runs before any route.
func TestMux_CountsEveryAnswerByRouteAndStatus(t *testing.T) {
	render := installMetrics(t)
	srv, _ := tokenAuthServer(t, "")
	srv.SetExtraMux(func(mux *http.ServeMux, _ func(http.Handler) http.Handler) {
		mux.Handle("GET /v1/boom", recoveryMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })))
	})
	h := srv.Mux()
	get := func(host, path string) int {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if got := get("localhost", "/v1/boom"); got != http.StatusInternalServerError {
		t.Fatalf("the panicking route answered %d", got)
	}
	if got := get("evil.example", "/healthz"); got != http.StatusMisdirectedRequest {
		t.Fatalf("a foreign host was answered %d", got)
	}
	out := render(lcotel.PromOptions{})
	for _, want := range []string{
		`loomcycle_http_requests_total{route="api",status="500"} 1`,
		`loomcycle_http_requests_total{route="health",status="421"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in:\n%s", want, out)
		}
	}
}
