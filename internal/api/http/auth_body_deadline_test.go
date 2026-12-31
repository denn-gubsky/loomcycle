package http

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
	s, st := tokenAuthServer(t, bodyDeadlineLegacy)
	seedToken(t, st, bodyDeadlineMember, "acme", "alice", []string{auth.ScopeRunsRead}, time.Time{})
	s.bodyReadTimeout = bodyDeadlineShort
	handler := s.Mux()
	if h != nil {
		handler = h(s)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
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
	}
}

// The deadline is for callers the check refuses: one it admits may take longer
// over its body, and does so on a connection where a request was just refused.
func TestAuthMiddleware_AnAdmittedCallersSlowBodyArrives(t *testing.T) {
	const size = 300 << 10
	conn, br := bodyDeadlineConn(t, func(s *Server) http.Handler {
		return recoveryMiddleware(s.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n, err := io.Copy(io.Discard, r.Body); err != nil || n != size {
				http.Error(w, fmt.Sprintf("read %d bytes: %v", n, err), http.StatusBadRequest)
			}
		})))
	})
	fmt.Fprint(conn, postHead("", "Content-Length: 2")+"{}")
	wantStatus(t, br, http.StatusUnauthorized)

	fmt.Fprint(conn, postHead(bodyDeadlineLegacy, fmt.Sprintf("Content-Length: %d", size)))
	time.Sleep(3 * bodyDeadlineShort)
	fmt.Fprint(conn, strings.Repeat("a", size))
	wantStatus(t, br, http.StatusOK)
}
