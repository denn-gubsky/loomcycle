package a2a

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// hastyWriter shortens every write deadline a handler sets on its response,
// so a test does not wait out the real one. It sets none of its own.
type hastyWriter struct {
	http.ResponseWriter
	within time.Duration
}

func (h hastyWriter) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() {
		t = time.Now().Add(h.within)
	}
	return http.NewResponseController(h.ResponseWriter).SetWriteDeadline(t)
}
func (h hastyWriter) FlushError() error {
	return http.NewResponseController(h.ResponseWriter).Flush()
}
func (h hastyWriter) Flush()                      { _ = h.FlushError() }
func (h hastyWriter) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// floodRunner's run is more text than the sockets between a server and a peer
// that does not read can hold. It says how its context stood at the end.
type floodRunner struct{ ended chan error }

func (f floodRunner) RunOnce(ctx context.Context, _ runner.RunInput, cb runner.RunCallbacks) error {
	text := strings.Repeat("a word or two, ", (64<<10)/15)
	for range 320 { // 20 MiB
		cb.OnEvent(providers.Event{Type: providers.EventText, Text: text})
	}
	f.ended <- ctx.Err()
	return nil
}

// A peer that keeps its connection open and stops reading its stream does not
// hold the task's run: it is handled as one that disconnected, whose run goes
// on to its end. Without a write deadline the run waits for the peer.
func TestA2A_PeerThatStopsReadingDoesNotHoldTheRun(t *testing.T) {
	const message = `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hi"}],"metadata":{"skillId":"research"}}}`
	for _, c := range []struct{ binding, path, body string }{
		{"rest", pathREST + "/message:stream", message},
		{"jsonrpc", pathJSONRPC, `{"jsonrpc":"2.0","id":"1","method":"SendStreamingMessage","params":` + message + `}`},
	} {
		t.Run(c.binding, func(t *testing.T) {
			run := floodRunner{ended: make(chan error, 1)}
			srv, err := New(t.Context(), Deps{Cfg: twoAgentCardCfg(), Store: fakeStore{}, Conn: noopConnector{}, Run: run})
			if err != nil {
				t.Fatal(err)
			}
			h := mountedHandler(srv)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.ServeHTTP(hastyWriter{w, 300 * time.Millisecond}, r)
			}))
			defer ts.Close()
			conn, err := net.Dial("tcp", ts.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			// Before ts.Close, which waits for the handler: the reset frees a
			// writer that is still blocked.
			defer func() {
				_ = conn.(*net.TCPConn).SetLinger(0)
				_ = conn.Close()
			}()
			fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", c.path, len(c.body), c.body)
			_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
			br := bufio.NewReaderSize(conn, 1<<10)
			for seen := ""; !strings.Contains(seen, "data:"); { // the stream's first event
				line, err := br.ReadString('\n')
				if err != nil {
					t.Fatalf("no event on the stream: %v (read %q)", err, seen)
				}
				seen += line
			}

			select {
			case err := <-run.ended:
				if err != nil {
					t.Errorf("the run's context ended with %v; its peer left, which does not stop a task", err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the run is still waiting for a peer that stopped reading")
			}
		})
	}
}
