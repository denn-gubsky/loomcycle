package http

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
)

const (
	bodyDeadlineLegacy = "legacy-secret-for-the-body-deadline-0123456789"
	bodyDeadlineMember = "member-secret-for-the-body-deadline-0123456789"
	bodyDeadlineShort  = 200 * time.Millisecond
)

// bodyDeadlineConn serves h, or the server's own mux when h is nil, under a
// short body deadline and returns a connection to it.
func bodyDeadlineConn(t *testing.T, h func(*Server) http.Handler) (net.Conn, *bufio.Reader) {
	t.Helper()
	return bodyDeadlineConnFor(t, bodyDeadlineLegacy, h)
}

// bodyDeadlineConnFor is bodyDeadlineConn for a server whose shared secret is
// legacy; "" is open mode.
func bodyDeadlineConnFor(t *testing.T, legacy string, h func(*Server) http.Handler) (net.Conn, *bufio.Reader) {
	t.Helper()
	s, st := tokenAuthServer(t, legacy)
	seedToken(t, st, bodyDeadlineMember, "acme", "alice", []string{auth.ScopeRunsRead}, time.Time{})
	s.bodyReadTimeout = bodyDeadlineShort
	handler := s.Mux()
	if h != nil {
		handler = h(s)
	}
	conn, err := dialServer(t.Context(), memoryServer(t, handler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	// A safety net, not a measurement.
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	return conn, bufio.NewReader(conn)
}

// postHead is a POST /v1/runs up to its body; framing is the body's header.
func postHead(bearer, framing string) string {
	head := "POST /v1/runs HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\n"
	if bearer != "" {
		head += "Authorization: Bearer " + bearer + "\r\n"
	}
	return head + framing + "\r\n\r\n"
}

func wantStatus(t *testing.T, br *bufio.Reader, want int) {
	t.Helper()
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no answer while the body is outstanding: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("answer = %s %s, want %d", resp.Status, b, want)
	}
}

// A caller the bearer check refuses cannot hold its connection by never
// sending the body it declared (the server has no ReadTimeout).
func TestAuthMiddleware_ARefusedCallersStalledBodyIsCutOff(t *testing.T) {
	const length, chunked = "Content-Length: 1000", "Transfer-Encoding: chunked"
	for _, tc := range []struct {
		name, bearer, framing string
		failures, want        int
	}{
		{"no bearer", "", length, 0, http.StatusUnauthorized},
		{"no bearer, chunked", "", chunked, 0, http.StatusUnauthorized},
		{"wrong bearer", "wrong-guess", length, 0, http.StatusUnauthorized},
		{"paused address", "wrong-guess", length, authguard.FailureLimit, http.StatusTooManyRequests},
		{"scope not held", bodyDeadlineMember, length, 0, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onFakeClock(t, func(t *testing.T) {
				conn, br := bodyDeadlineConn(t, nil)
				for range tc.failures {
					fmt.Fprint(conn, postHead("wrong-guess", "Content-Length: 2")+"{}")
					wantStatus(t, br, http.StatusUnauthorized)
				}
				fmt.Fprint(conn, postHead(tc.bearer, tc.framing))
				wantStatus(t, br, tc.want)
				if _, err := br.ReadByte(); err != io.EOF {
					t.Fatalf("after the refusal: %v, want the connection closed", err)
				}
			})
		})
	}
}

// The deadline is for callers the check refuses: one it admits may take longer
// over its body, and does so on a connection where a request was just refused.
func TestAuthMiddleware_AnAdmittedCallersSlowBodyArrives(t *testing.T) {
	const size = 300 << 10
	conn, br := bodyDeadlineConn(t, func(s *Server) http.Handler {
		return s.bodyDeadline(s.authMiddleware(readsBody(size)))
	})
	fmt.Fprint(conn, postHead("", "Content-Length: 2")+"{}")
	wantStatus(t, br, http.StatusUnauthorized)

	fmt.Fprint(conn, postHead(bodyDeadlineLegacy, fmt.Sprintf("Content-Length: %d", size)))
	time.Sleep(3 * bodyDeadlineShort)
	fmt.Fprint(conn, strings.Repeat("a", size))
	wantStatus(t, br, http.StatusOK)
}

// readsBody answers 200 to a body of size bytes that arrived whole.
func readsBody(size int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n, err := io.Copy(io.Discard, r.Body); err != nil || n != size {
			http.Error(w, fmt.Sprintf("read %d bytes: %v", n, err), http.StatusBadRequest)
		}
	})
}

// No route waits for ever on a body, whoever sends it and whether or not the
// route takes one.
func TestMux_AStalledBodyIsCutOffOnEveryKindOfRoute(t *testing.T) {
	const stalled = " HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1000\r\n"
	for _, tc := range []struct {
		name, request string
		open          bool
		want          int
	}{
		{"unknown path", "POST /no/such/path" + stalled, false, http.StatusNotFound},
		{"method not served", "POST /readyz" + stalled, false, http.StatusMethodNotAllowed},
		{"public read", "GET /healthz" + stalled, false, http.StatusOK},
		// Longer than net/http's write buffer, so it reads the rest of the
		// body while the handler still writes.
		{"public read, long answer", "GET /v1/openapi.json" + stalled, false, http.StatusOK},
		{"preflight", "OPTIONS /v1/_oauth/token" + stalled, false, http.StatusForbidden},
		{"open mode, unknown path", "POST /no/such/path" + stalled, true, http.StatusNotFound},
		{"open mode, refused by its guard", "POST /v1/runs" + stalled + "Sec-Fetch-Site: cross-site\r\n", true, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onFakeClock(t, func(t *testing.T) {
				legacy := bodyDeadlineLegacy
				if tc.open {
					legacy = ""
				}
				conn, br := bodyDeadlineConnFor(t, legacy, nil)
				fmt.Fprint(conn, tc.request+"\r\n{")
				wantStatus(t, br, tc.want)
				if _, err := br.ReadByte(); err != io.EOF {
					t.Fatalf("after the answer: %v, want the connection closed", err)
				}
			})
		})
	}
}

// An admitted caller has no deadline while its handler runs, and has one for
// what the handler left unread (a 503 while the runtime is paused).
func TestBodyDeadline_ComesBackWhenAnAdmittedCallerIsRefused(t *testing.T) {
	for name, legacy := range map[string]string{"bearer": bodyDeadlineLegacy, "open mode": ""} {
		t.Run(name, func(t *testing.T) {
			onFakeClock(t, func(t *testing.T) {
				conn, br := bodyDeadlineConnFor(t, legacy, func(s *Server) http.Handler {
					return s.bodyDeadline(s.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						http.Error(w, "paused", http.StatusServiceUnavailable)
					})))
				})
				fmt.Fprint(conn, postHead(legacy, "Content-Length: 1000"))
				wantStatus(t, br, http.StatusServiceUnavailable)
				if _, err := br.ReadByte(); err != io.EOF {
					t.Fatalf("after the refusal: %v, want the connection closed", err)
				}
			})
		})
	}
}

// Open mode admits everyone, so a slow upload arrives there too, and the
// connection serves the next request after it.
func TestBodyDeadline_AnOpenModeSlowBodyArrives(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		const size = 300 << 10
		conn, br := bodyDeadlineConnFor(t, "", func(s *Server) http.Handler {
			return s.bodyDeadline(s.authMiddleware(readsBody(size)))
		})
		for range 2 {
			fmt.Fprint(conn, postHead("", fmt.Sprintf("Content-Length: %d", size)))
			time.Sleep(3 * bodyDeadlineShort)
			fmt.Fprint(conn, strings.Repeat("a", size))
			wantStatus(t, br, http.StatusOK)
		}
	})
}

// A stream answered to a caller whose body arrived outlives the deadline, on an
// admitted route and on a public one.
func TestBodyDeadline_AStreamIsNotCut(t *testing.T) {
	stream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
			_, _ = io.WriteString(w, "cut off")
		case <-time.After(3 * bodyDeadlineShort):
			_, _ = io.WriteString(w, "served")
		}
	})
	for name, h := range map[string]func(*Server) http.Handler{
		"admitted": func(s *Server) http.Handler { return s.bodyDeadline(s.authMiddleware(stream)) },
		"public":   func(s *Server) http.Handler { return s.bodyDeadline(stream) },
	} {
		t.Run(name, func(t *testing.T) {
			onFakeClock(t, func(t *testing.T) {
				conn, br := bodyDeadlineConn(t, h)
				fmt.Fprint(conn, postHead(bodyDeadlineLegacy, "Content-Length: 2")+"{}")
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if b, _ := io.ReadAll(resp.Body); string(b) != "served" {
					t.Fatalf("answer = %q, want it served past the deadline", b)
				}
			})
		})
	}
}
