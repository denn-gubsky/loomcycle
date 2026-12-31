package http

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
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

// floodProvider's turn is more text than the sockets between a server and a
// client that does not read can hold.
type floodProvider struct{}

func (floodProvider) ID() string                  { return "stub" }
func (floodProvider) Probe(context.Context) error { return nil }
func (floodProvider) ListModels(context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (floodProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (floodProvider) Call(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	ch := make(chan providers.Event)
	go func() {
		defer close(ch)
		text := strings.Repeat("a word or two, ", (256<<10)/15)
		const frames = 40 // 10 MiB; Linux gives a socket at most 4 MiB to send from
		for i := 0; i <= frames; i++ {
			ev := providers.Event{Type: providers.EventText, Text: text}
			if i == frames { // the turn's end
				ev = providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}}
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

var stalledIDs = regexp.MustCompile(`"agent_id":"([^"]+)".*"run_id":"([^"]+)"`)

// stalledRun starts a run over a connection its client stops reading once it
// has the run's ids. handlerDone closes when the start's handler returns.
func stalledRun(t *testing.T, extra string) (ts *httptest.Server, st store.Store, agentID, runID string, handlerDone chan struct{}) {
	t.Helper()
	srv, st := newStubProviderServer(t, floodProvider{})
	srv.SetSteerRegistry(steer.NewRegistry(0))
	mux := srv.Mux()
	handlerDone = make(chan struct{})
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/runs" {
			defer close(handlerDone)
		}
		mux.ServeHTTP(hastyWriter{w, 300 * time.Millisecond}, r)
	}))
	t.Cleanup(ts.Close)

	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// Runs before ts.Close, which waits for the handler: the reset frees a
	// writer that is still blocked.
	t.Cleanup(func() {
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
	})
	body := goldenRunBody("default", "hi", extra)
	// localhost: open mode answers no other name (openModeGuard).
	fmt.Fprintf(conn, "POST /v1/runs HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	br := bufio.NewReaderSize(conn, 1<<10)
	// A refusal keeps the connection open, so it would read as a silent stream.
	if status, err := br.ReadString('\n'); err != nil || !strings.Contains(status, " 200 ") {
		t.Fatalf("the run did not start: %q, %v", status, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("no agent frame on the stream: %v", err)
		}
		if m := stalledIDs.FindStringSubmatch(line); m != nil {
			return ts, st, m[1], m[2], handlerDone
		}
	}
}

// waitHandler fails when the start's handler is still in its stream write
// long after the write's deadline: a hang guard, not a time bound.
func waitHandler(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the handler is still blocked writing to a client that stopped reading")
	}
}

// A client that keeps its connection open and stops reading is a client that
// left: its run ends cancelled and gives back its slot, instead of standing in
// the write for as long as the connection stays up.
func TestRuns_ClientThatStopsReadingEndsItsRun(t *testing.T) {
	_, st, _, runID, handlerDone := stalledRun(t, "")
	waitHandler(t, handlerDone)
	assertCallerCancelled(t, st, runID, "client disconnected")
}

// An interactive run outlives the client that stopped reading, as it does one
// that disconnected: its turn finishes and it parks for the next.
func TestRuns_InteractiveRunOutlivesAClientThatStopsReading(t *testing.T) {
	ts, st, agentID, runID, handlerDone := stalledRun(t, `"interactive":true`)
	waitHandler(t, handlerDone)

	deadline := time.Now().Add(20 * time.Second)
	var cursor int64
	for parked := false; !parked; {
		evs, err := st.GetRunEventsSince(t.Context(), runID, cursor, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			cursor = ev.Seq
			parked = parked || ev.Type == string(providers.EventAwaitingInput)
		}
		if !parked && time.Now().After(deadline) {
			t.Fatalf("the run did not park after its turn (last event seq %d)", cursor)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if run, err := st.GetRun(t.Context(), runID); err != nil || store.IsTerminalRunStatus(run.Status) {
		t.Errorf("run status = %q (err %v), want it still running", run.Status, err)
	}

	resp, err := http.Post(ts.URL+"/v1/agents/"+agentID+"/cancel", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	waitRunStatus(t, st, runID, store.RunCancelled)
}
