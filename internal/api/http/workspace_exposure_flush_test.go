package http

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// failedFlush is the server's own writer once a client has stopped reading.
type failedFlush struct {
	*httptest.ResponseRecorder
	err error
}

func (f failedFlush) FlushError() error { return f.err }

// A writer with Flush alone tells http.ResponseController that every flush
// worked.
func TestExposureWriters_AFailedFlushIsReported(t *testing.T) {
	stalled := errors.New("i/o timeout")
	gate := &exposureGate{lim: exposeRouteLimits{BytesPerSecond: 1 << 20}}
	for name, wrap := range map[string]func(http.ResponseWriter) http.ResponseWriter{
		"exposureWriter": func(w http.ResponseWriter) http.ResponseWriter { return newExposureWriter(w) },
		"rateWriter": func(w http.ResponseWriter) http.ResponseWriter {
			return &rateWriter{ResponseWriter: w, wait: func(int) time.Duration { return 0 }}
		},
		"both, as the route stacks them": func(w http.ResponseWriter) http.ResponseWriter {
			return gate.limitBytes(newExposureWriter(w), "ws")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := wrap(failedFlush{httptest.NewRecorder(), stalled})
			if err := http.NewResponseController(w).Flush(); !errors.Is(err, stalled) {
				t.Errorf("flush = %v, want the server's own error", err)
			}
		})
	}
}

// A flush may be what sends the head, so it must send the guarded one.
func TestExposureWriter_AFlushSendsTheGuardedHead(t *testing.T) {
	rec := httptest.NewRecorder()
	w := newExposureWriter(rec)
	w.Header().Set("Set-Cookie", "a=b")
	w.Header().Set("Content-Type", "text/event-stream")
	if err := http.NewResponseController(w).Flush(); err != nil {
		t.Fatal(err)
	}
	sent := rec.Result().Header
	if !rec.Flushed || sent.Get("Content-Type") != "text/event-stream" {
		t.Errorf("flushed = %v with head %v, want the page's head sent", rec.Flushed, sent)
	}
	if sent.Get("Content-Security-Policy") != exposurePolicy || sent.Get("Set-Cookie") != "" {
		t.Errorf("head = %v, want the sandbox policy and no cookie", sent)
	}
}
