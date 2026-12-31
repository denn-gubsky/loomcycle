// Package streamwrite writes a long-lived HTTP response, such as an SSE
// stream, to a client that may stop reading.
//
// The HTTP server sets no write timeout, because a stream may live for hours.
// Without one, a client that keeps its connection open and does not read
// blocks the write for good once the socket buffers are full, and with it
// whatever writes: a run's loop, which then holds its slot and cannot be
// cancelled, since cancelling a context does not unblock a write. So each
// frame gets a deadline of its own, and none runs between frames.
//
// A gRPC stream's messages get the same in the grpcsend package below.
package streamwrite

import (
	"errors"
	"net/http"
	"os"
	"time"
)

const (
	// Timeout is how long a client may take nothing before its stream is
	// ended. A frame is written once the kernel's send buffer has room for
	// it, so a working link, however slow, has to drain only part of that
	// buffer in this time; a mobile client may also lose its link for a while
	// and come back. 60s is nginx's default send_timeout.
	Timeout = 60 * time.Second
	// minRate is the slowest a frame larger than the buffers may be taken,
	// in bytes per second: it adds to Timeout.
	minRate = 16 << 10
)

// Writer writes frames to one response. It is not safe for concurrent use.
//
// net/http cancels the request's context when a write to its connection fails,
// a passed deadline included, so whatever ends with a client that disconnects
// ends with one that stopped reading. Any http.ResponseWriter wrapped around
// the server's own must have Unwrap, or the deadline does not reach it.
type Writer struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
	armed   bool
	err     error
}

// New returns a Writer for w.
func New(w http.ResponseWriter) *Writer { return newWriter(w, Timeout) }

func newWriter(w http.ResponseWriter, timeout time.Duration) *Writer {
	return &Writer{w: w, rc: http.NewResponseController(w), timeout: timeout}
}

// Write writes p, or fails once its deadline passes. After a failure every
// Write and Flush returns that error at once. The deadline stays until Flush.
func (s *Writer) Write(p []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	s.arm(len(p))
	n, err := s.w.Write(p)
	s.err = err
	return n, err
}

// Flush sends what was written, under the last Write's deadline, and lifts
// the deadline: a stream may then be quiet for as long as it likes.
func (s *Writer) Flush() error {
	if s.err != nil {
		return s.err
	}
	if !s.armed {
		s.arm(0)
	}
	// A writer that cannot flush is not a client that left.
	if err := s.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.err = err
		return err
	}
	_ = s.rc.SetWriteDeadline(time.Time{})
	s.armed = false
	return nil
}

// Finish puts a deadline on what net/http writes to end the response. Call it
// last, before the handler returns; the server lifts it before the
// connection's next request.
func (s *Writer) Finish() {
	if s.err == nil {
		s.arm(0)
	}
}

// arm sets the deadline for writing n bytes. A writer without deadlines (a
// test's recorder) is written without one.
func (s *Writer) arm(n int) {
	_ = s.rc.SetWriteDeadline(time.Now().Add(Allowance(s.timeout, n)))
	s.armed = true
}

// Allowance is how long a client may take over n bytes: timeout, and more for
// a frame larger than the buffers.
func Allowance(timeout time.Duration, n int) time.Duration {
	return timeout + time.Duration(n)*time.Second/minRate
}

// Handler serves next with every write under Writer's deadlines: for a
// handler that writes its stream itself and sets none, such as an SDK's. When
// a client stopped reading, stalled is called once next has returned.
func Handler(next http.Handler, stalled func(*http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := New(w)
		next.ServeHTTP(&responseWriter{ResponseWriter: w, out: out}, r)
		out.Finish()
		if errors.Is(out.err, os.ErrDeadlineExceeded) {
			stalled(r)
		}
	})
}

// responseWriter is a response whose body goes through out.
type responseWriter struct {
	http.ResponseWriter
	out *Writer
}

func (w *responseWriter) Write(p []byte) (int, error) { return w.out.Write(p) }

// Flush drops the error, as http.Flusher must; the next Write returns it.
func (w *responseWriter) Flush() { _ = w.out.Flush() }

// FlushError is what http.ResponseController calls.
func (w *responseWriter) FlushError() error { return w.out.Flush() }

// Unwrap lets http.ResponseController reach the server's own writer.
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
