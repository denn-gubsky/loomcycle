package http

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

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

// A body that stalls is cut off by its deadline, which also ends the request's
// context: a 5xx the handler then answers counts as 499, any other status as
// itself. The counter is around the body deadline, so this also fails if the
// deadline no longer reaches the connection through it.
func TestMux_CountsAStalledBodyByItsAnswer(t *testing.T) {
	for _, tc := range []struct {
		answer  int    // what the caller gets
		counted string // the counter's status label
	}{
		{http.StatusInternalServerError, "499"},
		{http.StatusBadRequest, "400"},
	} {
		t.Run(fmt.Sprintf("%d counts as %s", tc.answer, tc.counted), func(t *testing.T) {
			render := installMetrics(t)
			srv, _ := tokenAuthServer(t, "")
			srv.bodyReadTimeout = bodyDeadlineShort
			srv.SetExtraMux(func(mux *http.ServeMux, _ func(http.Handler) http.Handler) {
				mux.HandleFunc("POST /v1/reads", func(w http.ResponseWriter, r *http.Request) {
					if _, err := io.Copy(io.Discard, r.Body); errors.Is(err, os.ErrDeadlineExceeded) {
						w.WriteHeader(tc.answer)
					}
				})
			})
			ts := httptest.NewServer(srv.Mux())
			t.Cleanup(ts.Close)
			conn, err := net.Dial("tcp", ts.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			// A safety net, not a measurement.
			_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
			fmt.Fprint(conn, "POST /v1/reads HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{")
			wantStatus(t, bufio.NewReader(conn), tc.answer)
			want := `loomcycle_http_requests_total{route="api",status="` + tc.counted + `"} 1`
			if out := render(lcotel.PromOptions{}); !strings.Contains(out, want) {
				t.Errorf("no %s in:\n%s", want, out)
			}
		})
	}
}
