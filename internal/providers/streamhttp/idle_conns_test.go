package streamhttp

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// An HTTP/1.1 backend (a local model server) needs a connection per call in
// flight. A second wave of calls must find the first wave's connections, not
// dial again.
func TestNewClient_ReusesConnectionsOfConcurrentHTTP1Calls(t *testing.T) {
	const inFlight = 16
	var opened atomic.Int64
	var wave atomic.Pointer[sync.WaitGroup]
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Answer only when the whole wave is here, so its calls overlap.
		wg := wave.Load()
		wg.Done()
		wg.Wait()
		_, _ = io.WriteString(w, "ok")
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	c := NewClient(time.Minute)
	defer c.CloseIdleConnections()
	for range 2 {
		arrived := new(sync.WaitGroup)
		arrived.Add(inFlight)
		wave.Store(arrived)
		var calls sync.WaitGroup
		for range inFlight {
			calls.Go(func() {
				resp, err := c.Post(srv.URL, "text/plain", strings.NewReader("hello"))
				if err != nil {
					t.Errorf("POST: %v", err)
					arrived.Done() // let the rest of the wave go
					return
				}
				defer resp.Body.Close()
				_, _ = io.Copy(io.Discard, resp.Body)
			})
		}
		calls.Wait()
	}
	if n := opened.Load(); n != inFlight {
		t.Errorf("two waves of %d calls opened %d connections, want %d", inFlight, n, inFlight)
	}
}
