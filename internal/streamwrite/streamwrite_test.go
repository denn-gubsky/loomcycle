package streamwrite

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

// A client that stops reading ends the stream at the deadline, and the
// request's context with it; later writes return at once.
func TestWriter_ClientThatStopsReadingFailsTheWrite(t *testing.T) {
	const timeout = 200 * time.Millisecond
	type outcome struct {
		err, later error
		ctxEnded   bool
		stalled    time.Duration
	}
	got := make(chan outcome, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := newWriter(w, timeout)
		frame := bytes.Repeat([]byte("x"), 4<<10) // small, so minRate adds no wait worth counting
		var o outcome
		var began time.Time
		for o.err == nil {
			began = time.Now()
			if _, o.err = s.Write(frame); o.err == nil {
				o.err = s.Flush()
			}
		}
		o.stalled = time.Since(began)
		_, o.later = s.Write(frame)
		select {
		case <-r.Context().Done():
			o.ctxEnded = true
		case <-time.After(5 * time.Second):
		}
		got <- o
	}))
	defer ts.Close()
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
	}()
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: t\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	select {
	case o := <-got:
		if !errors.Is(o.err, os.ErrDeadlineExceeded) {
			t.Errorf("write failed with %v, want a passed deadline", o.err)
		}
		if !errors.Is(o.later, os.ErrDeadlineExceeded) {
			t.Errorf("a later write returned %v, want the first failure", o.later)
		}
		if !o.ctxEnded {
			t.Error("the request's context did not end with the failed write")
		}
		if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") != "1" && o.stalled > 10*timeout {
			t.Errorf("the write gave up after %v, want about %v", o.stalled, timeout)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the write is still blocked on a client that stopped reading")
	}
}

// A stream quiet for longer than the timeout is not cut, and neither is the
// next request on its connection.
func TestWriter_QuietStreamAndReusedConnectionOutliveTheDeadline(t *testing.T) {
	const timeout = 200 * time.Millisecond
	var remotes []string // one request at a time
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remotes = append(remotes, r.RemoteAddr)
		s := newWriter(w, timeout)
		defer s.Finish()
		for _, f := range []string{"one ", "two"} {
			if _, err := io.WriteString(s, f); err != nil {
				t.Errorf("write %q: %v", f, err)
			}
			if err := s.Flush(); err != nil {
				t.Errorf("flush %q: %v", f, err)
			}
			time.Sleep(2 * timeout)
		}
	}))
	defer ts.Close()
	for range 2 {
		resp, err := ts.Client().Get(ts.URL)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(body) != "one two" {
			t.Fatalf("body = %q, %v; want the whole stream", body, err)
		}
		time.Sleep(2 * timeout)
	}
	if len(remotes) != 2 || remotes[0] != remotes[1] {
		t.Errorf("requests came from %v, want one reused connection", remotes)
	}
}

// Handler bounds the writes of a handler that sets no deadline and drops its
// flush errors, as an SDK's stream writer does, and says that it did.
func TestHandler_BoundsAHandlerThatSetsNoDeadline(t *testing.T) {
	served, stalled := make(chan error, 1), make(chan string, 1)
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/short" {
			_, _ = io.WriteString(w, "short")
			return
		}
		frame := bytes.Repeat([]byte("x"), 4<<10)
		var err error
		for err == nil {
			_, err = w.Write(frame)
			w.(http.Flusher).Flush()
		}
		served <- err
	}), func(r *http.Request) { stalled <- r.URL.Path })
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(hastyWriter{w}, r)
	}))
	defer ts.Close()

	resp, err := ts.Client().Get(ts.URL + "/short")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != "short" {
		t.Fatalf("a plain answer = %q, %v", body, err)
	}

	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
	}()
	if _, err := io.WriteString(conn, "GET /stream HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("write failed with %v, want a passed deadline", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the write is still blocked on a client that stopped reading")
	}
	if path := <-stalled; path != "/stream" {
		t.Errorf("stalled was called for %q, want only the stream", path)
	}
}

// hastyWriter turns every write deadline into one 200 ms away.
type hastyWriter struct{ http.ResponseWriter }

func (h hastyWriter) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() {
		t = time.Now().Add(200 * time.Millisecond)
	}
	return http.NewResponseController(h.ResponseWriter).SetWriteDeadline(t)
}
func (h hastyWriter) Flush()                      { h.ResponseWriter.(http.Flusher).Flush() }
func (h hastyWriter) Unwrap() http.ResponseWriter { return h.ResponseWriter }
