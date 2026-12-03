package http

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/pause"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// heldTurnProvider holds its first call in flight: it streams a line, signals
// started, and finishes only when release is closed. Every later call finishes
// at once, so a run admitted by mistake ends the test with an assertion, not a
// hang.
type heldTurnProvider struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (p *heldTurnProvider) ID() string                    { return "stub" }
func (p *heldTurnProvider) Probe(_ context.Context) error { return nil }
func (p *heldTurnProvider) ListModels(_ context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (p *heldTurnProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (p *heldTurnProvider) Call(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	ch := make(chan providers.Event, 4)
	if p.calls.Add(1) > 1 {
		ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
		close(ch)
		return ch, nil
	}
	go func() {
		defer close(ch)
		ch <- providers.Event{Type: providers.EventText, Text: "working"}
		select {
		case p.started <- struct{}{}:
		default:
		}
		select {
		case <-p.release:
			ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
		case <-ctx.Done():
		}
	}()
	return ch, nil
}

// TestReplicaIDClash_RefusesNewRunsAndLetsInFlightFinish: once another process
// has claimed this replica's id (the owner's ruling on #3228: stop admitting
// runs), a new run is refused on every surface with a reason naming the
// clash, a run already in flight completes, and an operator pause + resume
// does not re-admit.
func TestReplicaIDClash_RefusesNewRunsAndLetsInFlightFinish(t *testing.T) {
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"agent": {Model: "stub-model", SystemPrompt: "hi"}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	cfg.Env.AuthToken = ""
	prov := &heldTurnProvider{started: make(chan struct{}, 1), release: make(chan struct{})}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "clash.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(4, 4, 100*time.Millisecond), st)
	mgr := pause.NewManager(st, 200*time.Millisecond)
	srv.SetPauseManager(mgr)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	post := func() (int, string) {
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
			`{"agent":"agent","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`))
		if err != nil {
			t.Errorf("post: %v", err)
			return 0, ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	type answer struct {
		code int
		body string
	}
	inFlight := make(chan answer, 1)
	go func() { c, b := post(); inFlight <- answer{c, b} }()
	select {
	case <-prov.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first run never reached its model call")
	}

	srv.SetReplicaIDClash()

	if code, body := post(); code != http.StatusServiceUnavailable || !strings.Contains(body, "LOOMCYCLE_REPLICA_ID") {
		t.Errorf("a new run after the clash: %d %s, want 503 naming LOOMCYCLE_REPLICA_ID", code, body)
	}
	if err := srv.pausedRunErr(); !errors.Is(err, runner.ErrReplicaIDClash) {
		t.Errorf("RunOnce admission (gRPC / webhook / A2A / scheduler) = %v, want ErrReplicaIDClash", err)
	}

	close(prov.release)
	select {
	case a := <-inFlight:
		if a.code != http.StatusOK || !strings.Contains(a.body, `"stop_reason":"end_turn"`) {
			t.Errorf("the run in flight: %d, want it to finish (end_turn):\n%s", a.code, a.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run in flight did not finish")
	}

	// An operator pause and resume is for a pause: the clash still stands.
	if _, err := mgr.Pause(context.Background(), 100*time.Millisecond); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if _, err := mgr.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if code, body := post(); code != http.StatusServiceUnavailable || !strings.Contains(body, "LOOMCYCLE_REPLICA_ID") {
		t.Errorf("a new run after an operator resume: %d %s, want still refused for the clash", code, body)
	}
}
