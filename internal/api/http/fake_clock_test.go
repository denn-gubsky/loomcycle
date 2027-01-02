package http

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// onFakeClock runs f in a testing/synctest bubble: time passes only while every
// goroutine f started is waiting, and then at once. A wait costs nothing there,
// and no machine is slow enough to miss a deadline.
//
// A goroutine that reads a real connection (httptest.NewServer) or waits for a
// mutex holds the clock, for good if the mutex's holder is asleep. So f uses
// memoryServer, does not test code that sleeps holding a mutex others want, and
// its SQLite stores have one connection each: a second would sleep, in the
// driver, until the first lets the database go. Nothing f starts may outlive it.
//
// A bound that is not met shows as a wait that took too long, not as a test that
// hangs: f has to measure it.
func onFakeClock(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	// The template the test stores are copied from lives as long as the process,
	// so its goroutines must not start inside a bubble.
	if _, err := teststore.Open(t, ":memory:"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		teststore.OneConnection(t)
		time.Sleep(time.Until(now)) // a bubble starts in the year 2000
		f(t)
	})
}

// memoryServer serves h on httptest's in-memory network, which onFakeClock
// needs, and looks like a loopback server to h. Only ts.Client() reaches it.
func memoryServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	ts := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if host, port, err := net.SplitHostPort(r.RemoteAddr); err == nil && host == "192.0.2.1" {
			r.RemoteAddr = net.JoinHostPort("127.0.0.1", port)
		}
		h.ServeHTTP(w, r)
	}))
	ts.Client() // starts it
	ts.URL = "http://127.0.0.1"
	return ts
}

// dialServer opens a bare connection to ts, in-memory or loopback.
func dialServer(ctx context.Context, ts *httptest.Server) (net.Conn, error) {
	return ts.Client().Transport.(*http.Transport).DialContext(ctx, "tcp", strings.TrimPrefix(ts.URL, "http://"))
}
