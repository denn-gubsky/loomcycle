package bodydeadline

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const short = 200 * time.Millisecond

// send writes raw to a server that serves next under the short deadline,
// leaves the connection open, and returns the answer's status and body;
// status 0 when none came.
func send(t *testing.T, raw string, next http.HandlerFunc) (int, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Set(w, r, short)
		next(w, r)
	}))
	// The connection closes first: Close waits for the requests in progress.
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	// A safety net for a server that never answers, not a measurement.
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestSet_AStalledBodyIsCutOff(t *testing.T) {
	const stalled = "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n{\"a\":"
	for name, next := range map[string]http.HandlerFunc{
		"read": func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
			}
		},
		// net/http reads the rest of the body before the answer goes out.
		"never read": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) },
	} {
		t.Run(name, func(t *testing.T) {
			if code, _ := send(t, stalled, next); code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 once the deadline passed", code)
			}
		})
	}
}

// An event stream is served for longer than the deadline, which must not end
// its context. This also holds net/http to taking the deadline off.
func TestSet_ARequestWhoseBodyArrivedOutlivesTheDeadline(t *testing.T) {
	const head = " / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n"
	for name, raw := range map[string]string{
		"no body": "GET" + head + "\r\n",
		"length":  "POST" + head + "Content-Length: 2\r\n\r\n{}",
		// The decoder stops at the end of the value, before the end of a
		// chunked body, which net/http then reads itself.
		"chunked": "POST" + head + "Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n1\r\n\n\r\n0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, got := send(t, raw, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					var v map[string]any
					if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
						t.Error(err)
					}
				}
				w.WriteHeader(http.StatusOK)
				_ = http.NewResponseController(w).Flush()
				select {
				case <-r.Context().Done():
					_, _ = io.WriteString(w, "cut off")
				case <-time.After(3 * short):
					_, _ = io.WriteString(w, "served")
				}
			})
			if got != "served" {
				t.Fatalf("answer = %q, want it served past the deadline", got)
			}
		})
	}
}

// The end of a chunked body can arrive after the value the decoder stops at. A
// handler that answers once, however late, is still answered for.
func TestSet_ALateAnswerIsDeliveredWhenTheBodyWasNotReadToItsEnd(t *testing.T) {
	code, got := send(t, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n", func(w http.ResponseWriter, r *http.Request) {
		var v map[string]any
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
			t.Error(err)
		}
		time.Sleep(2 * short)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "served")
	})
	if code != http.StatusOK || got != "served" {
		t.Fatalf("answer = %d %q, want 200 served", code, got)
	}
}

func TestBuffer_GivesWhatArrivedAndThenTheError(t *testing.T) {
	for _, tc := range []struct {
		body, want string
		tooLarge   bool
	}{{"1234", "1234", false}, {"12345", "1234", true}} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
		Buffer(httptest.NewRecorder(), r, 4, 0)
		b, err := io.ReadAll(r.Body)
		var tooLarge *http.MaxBytesError
		if string(b) != tc.want || errors.As(err, &tooLarge) != tc.tooLarge || (err != nil) != tc.tooLarge {
			t.Errorf("%q under a limit of 4: %q, %v", tc.body, b, err)
		}
	}
}
