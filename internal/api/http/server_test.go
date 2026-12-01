package http

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/webui"
)

// stubProvider replays a fixed event sequence, ignoring the request entirely.
// If preEvents are set and req.OnEvent is non-nil, they are fired
// synchronously through the OnEvent callback before the channel events —
// simulating a driver that emitted EventRetry during a 429 sleep.
type stubProvider struct {
	events    []providers.Event
	preEvents []providers.Event
}

func (s *stubProvider) ID() string                    { return "stub" }
func (s *stubProvider) Probe(_ context.Context) error { return nil }
func (s *stubProvider) ListModels(_ context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (s *stubProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (s *stubProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	if req.OnEvent != nil {
		for _, ev := range s.preEvents {
			req.OnEvent(ev)
		}
	}
	ch := make(chan providers.Event, len(s.events))
	for _, ev := range s.events {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

type stubResolver struct{ p providers.Provider }

func (r *stubResolver) Get(_ string) (providers.Provider, error) { return r.p, nil }

func TestHandleRunsSSE(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model", Tools: []string{"Read"}, SystemPrompt: "be brief"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	cfg.Env.AuthToken = "" // open mode for tests
	provider := &stubProvider{events: []providers.Event{
		{Type: providers.EventText, Text: "hello"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 5, OutputTokens: 1}},
	}}
	sem := concurrency.New(4, 4, 100*time.Millisecond)
	srv := New(cfg, &stubResolver{p: provider}, []tools.Tool{}, sem, nil)

	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
	))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("content-type = %q", ct)
	}

	// Read SSE frames. v0.4 announces agent_id in a side-channel
	// "agent" frame before the loop emits its first model event;
	// agent → started → text → usage → done.
	got := readEvents(t, resp.Body)
	wantTypes := []string{"agent", "started", "text", "usage", "done"}
	if len(got) != len(wantTypes) {
		t.Fatalf("got %d frames %v, want %d %v", len(got), got, len(wantTypes), wantTypes)
	}
	for i, w := range wantTypes {
		if got[i] != w {
			t.Errorf("frame %d: got %q want %q", i, got[i], w)
		}
	}
}

// v0.3.2 end-to-end: a driver that fires EventRetry through req.OnEvent
// (as our drivers do during a 429 sleep) must surface as `event: retry`
// over SSE, ahead of the main response events. Adapter UIs read this to
// show "waiting on rate limit" live.
func TestHandleRunsSSEEmitsRetryFrame(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model", Tools: []string{"Read"}},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	cfg.Env.AuthToken = ""
	provider := &stubProvider{
		preEvents: []providers.Event{{
			Type: providers.EventRetry,
			Retry: &providers.RetryInfo{
				Provider: "stub",
				Attempt:  1,
				WaitMs:   12345,
				Reason:   "retry-after header",
			},
		}},
		events: []providers.Event{
			{Type: providers.EventText, Text: "hi"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		},
	}
	sem := concurrency.New(4, 4, 100*time.Millisecond)
	srv := New(cfg, &stubResolver{p: provider}, []tools.Tool{}, sem, nil)

	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
	))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	frames := readFrames(t, resp.Body)

	// Must see a retry frame somewhere in the stream, with the full payload
	// the adapter UI needs.
	var retry *sseFrame
	for i := range frames {
		if frames[i].Event == "retry" {
			retry = &frames[i]
			break
		}
	}
	if retry == nil {
		var types []string
		for _, f := range frames {
			types = append(types, f.Event)
		}
		t.Fatalf("no retry frame in stream, got events: %v", types)
	}
	r, ok := retry.Data["retry"].(map[string]any)
	if !ok {
		t.Fatalf("retry frame has no .retry object: %#v", retry.Data)
	}
	if r["provider"] != "stub" {
		t.Errorf("retry.provider = %v, want stub", r["provider"])
	}
	if r["attempt"].(float64) != 1 {
		t.Errorf("retry.attempt = %v, want 1", r["attempt"])
	}
	if r["wait_ms"].(float64) != 12345 {
		t.Errorf("retry.wait_ms = %v, want 12345", r["wait_ms"])
	}
	if r["reason"] != "retry-after header" {
		t.Errorf("retry.reason = %v, want 'retry-after header'", r["reason"])
	}
}

func TestHealthz(t *testing.T) {
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	// v0.8.21: response is JSON {ok, metrics_enabled}. metrics
	// sampler isn't wired in this test, so metrics_enabled must
	// be false — the Activity Monitor UI keys off this flag to
	// render its "metrics off" empty state immediately, without
	// probing /v1/_metrics and getting 503.
	var body struct {
		OK             bool `json:"ok"`
		MetricsEnabled bool `json:"metrics_enabled"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.OK {
		t.Errorf("ok = %v, want true", body.OK)
	}
	if body.MetricsEnabled {
		t.Errorf("metrics_enabled = %v, want false (sampler not wired in test)", body.MetricsEnabled)
	}
}

// TestHealthz_ClusterViewOmittedWhenCoordUnset pins the back-compat
// guarantee in the v0.12.0 RFC: single-replica deployments (SetCoord
// never called) must see /healthz response shape unchanged from
// v0.11.x. The check is strict — any unexpected new key in the JSON
// object means we've broken a wire contract.
func TestHealthz_ClusterViewOmittedWhenCoordUnset(t *testing.T) {
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, found := raw["replica_id"]; found {
		t.Errorf("replica_id present when coord is unset: %v", raw)
	}
	if _, found := raw["replicas"]; found {
		t.Errorf("replicas present when coord is unset: %v", raw)
	}
}

// TestHealthz_ReportsUIAPILevel: /healthz carries the API level the Web UI is
// built against, so a deployer can check a UI bundle's manifest range against
// the running binary before pointing LOOMCYCLE_WEBUI_DIR at it.
func TestHealthz_ReportsUIAPILevel(t *testing.T) {
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	var body struct {
		UIAPILevel *int `json:"ui_api_level"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	if body.UIAPILevel == nil || *body.UIAPILevel != webui.APILevel {
		t.Fatalf("ui_api_level = %v, want %d; body=%s", body.UIAPILevel, webui.APILevel, rec.Body.String())
	}
}

// TestHealthz_ReportsEmbeddedUIByDefault: with no bundle configured /healthz
// says the embedded UI is served, with no version and no fallback reason.
func TestHealthz_ReportsEmbeddedUIByDefault(t *testing.T) {
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	var body struct {
		UIBundle map[string]any `json:"ui_bundle"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.UIBundle) != 1 || body.UIBundle["source"] != webui.SourceEmbedded {
		t.Fatalf("ui_bundle = %v, want only source=embedded", body.UIBundle)
	}
}

// writeWebUIBundle writes a two-file Web UI bundle with a correct manifest
// for the binary's API level.
func writeWebUIBundle(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	digests := map[string]string{}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		digests[name] = hex.EncodeToString(sum[:])
	}
	raw, _ := json.Marshal(map[string]any{
		"ui_version": "9.9.9", "api_level_min": webui.APILevel, "api_level_max": webui.APILevel, "files": digests,
	})
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestHealthz_UIBundleFromDirIsServedAndReported: a verified bundle handed to
// the server is what /ui serves, and /healthz reports its source and version
// but never the directory it came from.
func TestHealthz_UIBundleFromDirIsServedAndReported(t *testing.T) {
	dir := writeWebUIBundle(t, map[string]string{
		"index.html":      "<!doctype html><title>from-dir</title>",
		"assets/app-1.js": "dir()",
	})
	b, st, err := webui.LoadConfigured(dir)
	if err != nil {
		t.Fatalf("LoadConfigured: %v", err)
	}
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	srv.SetWebUIBundle(b, st)
	mux := srv.Mux()

	for target, want := range map[string]string{
		"/ui":                 "<!doctype html><title>from-dir</title>",
		"/ui/assets/app-1.js": "dir()",
		"/ui/agents/deep":     "<!doctype html><title>from-dir</title>",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("%s: %d %q, want 200 %q", target, rec.Code, rec.Body.String(), want)
		}
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if strings.Contains(rec.Body.String(), dir) {
		t.Errorf("/healthz leaks the bundle directory: %s", rec.Body.String())
	}
	var body struct {
		UIBundle webui.Status `json:"ui_bundle"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.UIBundle != (webui.Status{Source: webui.SourceDir, UIVersion: "9.9.9"}) {
		t.Errorf("ui_bundle = %+v, want dir 9.9.9", body.UIBundle)
	}
}

// TestHealthz_RefusedUIBundleReportsReasonWithoutPath: a bundle that fails
// verification leaves the embedded UI in place, and /healthz names the reason
// code — not the path, not the offending file.
func TestHealthz_RefusedUIBundleReportsReasonWithoutPath(t *testing.T) {
	dir := writeWebUIBundle(t, map[string]string{"index.html": "ok"})
	if err := os.WriteFile(filepath.Join(dir, "stray-file.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, st, err := webui.LoadConfigured(dir)
	if err == nil || b != nil {
		t.Fatalf("stray file accepted: b=%v err=%v", b, err)
	}
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	srv.SetWebUIBundle(b, st)
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	for _, leak := range []string{dir, "stray-file"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("/healthz leaks %q: %s", leak, rec.Body.String())
		}
	}
	var body struct {
		UIBundle webui.Status `json:"ui_bundle"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.UIBundle != (webui.Status{Source: webui.SourceEmbedded, FallbackReason: webui.ReasonFileUnlisted}) {
		t.Errorf("ui_bundle = %+v, want embedded + %s", body.UIBundle, webui.ReasonFileUnlisted)
	}
}

// fakeReplicaLister stubs the v0.12.0 cluster-view dependency for
// healthz tests without standing up a Postgres fixture.
type fakeReplicaLister struct {
	rows []coord.Replica
	err  error
}

func (f *fakeReplicaLister) ListReplicas(ctx context.Context) ([]coord.Replica, error) {
	return f.rows, f.err
}

// IsReplicaAlive answers from the fake's rows the way the replicas table does:
// a row whose heartbeat is within the threshold is alive, a stale or missing
// row is not.
func (f *fakeReplicaLister) IsReplicaAlive(ctx context.Context, id string, threshold time.Duration) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	for _, r := range f.rows {
		if r.ID == id {
			return time.Since(r.LastHeartbeatAt) < threshold, nil
		}
	}
	return false, nil
}

func TestHealthz_ClusterViewIncludedWhenCoordSet(t *testing.T) {
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	now := time.Now()
	srv.SetCoord(nil, &fakeReplicaLister{rows: []coord.Replica{
		{ID: "rep-a", Hostname: "host-a", StartedAt: now, LastHeartbeatAt: now, Version: "v0.12.0"},
		{ID: "rep-b", Hostname: "host-b", StartedAt: now, LastHeartbeatAt: now, Version: "v0.12.0"},
	}}, "rep-a")
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	var body struct {
		OK        bool            `json:"ok"`
		ReplicaID string          `json:"replica_id"`
		Replicas  []coord.Replica `json:"replicas"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.ReplicaID != "rep-a" {
		t.Errorf("replica_id = %q, want rep-a", body.ReplicaID)
	}
	if len(body.Replicas) != 2 {
		t.Fatalf("got %d replicas, want 2: %+v", len(body.Replicas), body.Replicas)
	}
}

// TestHealthz_ListErrorDoesNotFailLivenessProbe — a transient DB
// hiccup must not knock /healthz off the air. The probe still returns
// 200 + ok:true; replica_id remains populated (it's in-memory and
// monitoring keyed off it must not see intermittent identity loss);
// only the replicas[] list is omitted on error.
func TestHealthz_ListErrorDoesNotFailLivenessProbe(t *testing.T) {
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	srv.SetCoord(nil, &fakeReplicaLister{err: errors.New("db unreachable")}, "rep-a")
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	var body struct {
		OK        bool            `json:"ok"`
		ReplicaID string          `json:"replica_id"`
		Replicas  []coord.Replica `json:"replicas"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if !body.OK {
		t.Errorf("ok = %v, want true even on list error", body.OK)
	}
	// replica_id MUST stay populated even when ListReplicas fails —
	// review-1 fix #4. Monitoring keyed off this field must not see
	// it disappear on transient DB hiccups.
	if body.ReplicaID != "rep-a" {
		t.Errorf("replica_id %q, want rep-a (must stay populated on list error)", body.ReplicaID)
	}
	if len(body.Replicas) != 0 {
		t.Errorf("replicas should be empty on list error, got %d", len(body.Replicas))
	}
}

func TestAuthRequired(t *testing.T) {
	cfg := &config.Config{
		Agents:      map[string]config.AgentDef{"default": {Model: "x"}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	cfg.Env.AuthToken = "secret"
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
}

// Regression: bodies larger than the cap (LOOMCYCLE_MAX_REQUEST_BYTES) are
// rejected, not silently read into memory. We send valid JSON whose `text`
// field is large enough to cross the configured cap — without MaxBytesReader
// the decoder reads it all and returns 200; with it, the request is rejected.
func TestRunsRejectsOversizedBody(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	// Pin a small cap (the default is now 16 MiB, RFC AT) so the rejection is
	// exercised without posting 16+ MiB.
	cfg.Env.MaxRequestBytes = 1 << 20
	provider := &stubProvider{events: []providers.Event{
		{Type: providers.EventDone, StopReason: "end_turn"},
	}}
	srv := New(cfg, &stubResolver{p: provider}, nil, concurrency.New(1, 1, time.Second), nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	// 2 MiB of "x" inside a valid JSON string — guaranteed to cross the 1 MiB cap.
	huge := strings.Repeat("x", 2<<20)
	body := `{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"` + huge + `"}]}]}`

	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	// Over-cap bodies return 413 (RFC AT; previously 400). Anything 2xx means
	// the cap was bypassed.
	if resp.StatusCode == http.StatusOK {
		t.Errorf("status = 200 — oversized body was accepted (MaxBytesReader missing)")
	}
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 400 or 413", resp.StatusCode)
	}
}

// Regression: requests with the wrong Content-Type get 415, not a confusing
// JSON parse error. Empty Content-Type is allowed (curl POST without -H).
func TestRunsRejectsWrongContentType(t *testing.T) {
	cfg := &config.Config{
		Agents:      map[string]config.AgentDef{"default": {Model: "x"}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/runs", "application/x-www-form-urlencoded", strings.NewReader(`agent=default`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("status = %d, want 415 for non-JSON content type", resp.StatusCode)
	}
}

// Regression: a panic in any /v1 handler returns 500 to the caller and
// keeps the process alive. Without recoveryMiddleware, the test would
// terminate with the panic propagating through the test harness.
func TestRecoveryMiddlewareCatchesPanic(t *testing.T) {
	cfg := &config.Config{
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)

	// Wrap a handler that always panics with the same recoveryMiddleware
	// the server uses. Verifies the middleware itself, independent of the
	// /v1/runs path's other validations.
	mux := http.NewServeMux()
	mux.Handle("/panic", recoveryMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("synthetic panic for test")
	})))
	_ = srv // keep srv referenced; not used here directly

	ts := httptest.NewServer(mux)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/panic")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 (panic should have been recovered)", resp.StatusCode)
	}
}

// nonFlushingWriter implements http.ResponseWriter but NOT http.Flusher.
// httptest's writers all implement Flusher, so we need this to exercise the
// "writer cannot stream" fallback path.
type nonFlushingWriter struct {
	header http.Header
	status int
	body   strings.Builder
}

func (n *nonFlushingWriter) Header() http.Header {
	if n.header == nil {
		n.header = make(http.Header)
	}
	return n.header
}
func (n *nonFlushingWriter) WriteHeader(s int)           { n.status = s }
func (n *nonFlushingWriter) Write(b []byte) (int, error) { return n.body.Write(b) }

// Regression: when the ResponseWriter doesn't support flushing, the handler
// must refuse cleanly with 500 instead of silently buffering every SSE frame
// until handler return.
func TestRunsRejectsNonFlushableWriter(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	srv := New(cfg, &stubResolver{p: &stubProvider{}}, nil, concurrency.New(1, 1, time.Second), nil)

	w := &nonFlushingWriter{}
	body := strings.NewReader(`{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`)
	req := httptest.NewRequest("POST", "/v1/runs", body)
	req.Header.Set("Content-Type", "application/json")
	srv.Mux().ServeHTTP(w, req)

	if w.status != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.status)
	}
	if !strings.Contains(w.body.String(), "streaming") {
		t.Errorf("body should mention streaming: %q", w.body.String())
	}
}

// Regression: when a Store is wired, /v1/runs records the session+run+events
// so a follow-up GetTranscript returns the full transcript. Also verifies
// the SSE stream announces the new session_id as a "session" frame so the
// caller can address continuation requests.
func TestRunsPersistsToStore(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	provider := &stubProvider{events: []providers.Event{
		{Type: providers.EventText, Text: "hello"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 5, OutputTokens: 1}},
	}}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := New(cfg, &stubResolver{p: provider}, nil, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	bodyStr := string(body)
	// The first frame must announce the session ID.
	if !strings.Contains(bodyStr, "event: session") {
		t.Errorf("missing session announcement in SSE stream:\n%s", bodyStr)
	}

	// Pull the session ID out of the announcement frame.
	sessionID := extractSessionID(bodyStr)
	if sessionID == "" {
		t.Fatalf("could not parse session_id from stream:\n%s", bodyStr)
	}

	transcript, err := st.GetTranscript(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	// Loop emits at least started, text, usage, done — same as v0.2 SSE.
	if len(transcript) < 4 {
		t.Errorf("transcript len = %d, want >= 4 (started/text/usage/done)", len(transcript))
	}
	wantTypes := map[string]bool{"started": true, "text": true, "done": true}
	for _, ev := range transcript {
		delete(wantTypes, ev.Type)
	}
	if len(wantTypes) > 0 {
		t.Errorf("missing event types in transcript: %v", wantTypes)
	}
}

// Regression: GET /v1/sessions/{id}/transcript returns the persisted events
// of a session that's already been run via POST /v1/runs. Tests the full
// chain: post → record → read back.
func TestTranscriptEndpointReturnsEvents(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	provider := &stubProvider{events: []providers.Event{
		{Type: providers.EventText, Text: "hi"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
	}}
	st, _ := storesqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()

	srv := New(cfg, &stubResolver{p: provider}, nil, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	// Create a session by running once.
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	sessionID := extractSessionID(string(body))
	if sessionID == "" {
		t.Fatalf("no session id in stream:\n%s", string(body))
	}

	// Now read transcript.
	tResp, err := http.Get(ts.URL + "/v1/sessions/" + sessionID + "/transcript")
	if err != nil {
		t.Fatal(err)
	}
	defer tResp.Body.Close()
	if tResp.StatusCode != 200 {
		t.Fatalf("transcript status = %d", tResp.StatusCode)
	}

	var got transcriptResponse
	if err := json.NewDecoder(tResp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Session.ID != sessionID {
		t.Errorf("session.id = %q, want %q", got.Session.ID, sessionID)
	}
	if len(got.Events) < 4 {
		t.Errorf("events len = %d, want >=4", len(got.Events))
	}
	// The text event must round-trip its Text field through the typed decode.
	var foundText bool
	for _, ev := range got.Events {
		if ev.Type == "text" && ev.Event.Text == "hi" {
			foundText = true
			break
		}
	}
	if !foundText {
		t.Errorf("no text event with Text=\"hi\" in transcript: %+v", got.Events)
	}
}

// Regression: GET on an unknown session returns 404, not 500.
func TestTranscriptEndpoint404OnUnknownSession(t *testing.T) {
	cfg := &config.Config{
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	st, _ := storesqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/v1/sessions/s_nope/transcript")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
}

// Regression: the transcript endpoint requires a Store to be configured.
// Without one, return 404 with a clear message rather than panicking.
func TestTranscriptEndpoint404WhenStoreNotConfigured(t *testing.T) {
	cfg := &config.Config{
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/v1/sessions/s_anything/transcript")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
}

// Regression: POST /v1/sessions/{id}/messages replays the prior transcript
// and runs the model with both the old conversation and the new user input.
// The provider stub records the messages it receives; the second request
// must see the first request's user message + assistant reply + the new
// user message.
func TestMessagesEndpointReplaysAndContinues(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	// First call returns "first reply"; second call returns "second reply".
	provider := &callableProvider{}
	provider.call = func(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
		// Note: callableProvider.Call has already appended req to .requests
		// under .mu; we read the index without re-locking.
		idx := len(provider.requests) - 1
		text := "first reply"
		if idx == 1 {
			text = "second reply"
		}
		evs := []providers.Event{
			{Type: providers.EventText, Text: text},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 2}},
		}
		ch := make(chan providers.Event, len(evs))
		for _, e := range evs {
			ch <- e
		}
		close(ch)
		return ch, nil
	}

	st, _ := storesqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()

	srv := New(cfg, &stubResolver{p: provider}, nil, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	// First call: fresh session.
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hello"}]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	sessionID := extractSessionID(string(body))
	if sessionID == "" {
		t.Fatalf("no session id from first call:\n%s", string(body))
	}

	// Second call: continuation on same session.
	resp2, err := http.Post(ts.URL+"/v1/sessions/"+sessionID+"/messages", "application/json", strings.NewReader(
		`{"segments":[{"role":"user","content":[{"type":"trusted-text","text":"and again"}]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("status = %d, body=%s", resp2.StatusCode, string(body2))
	}
	if !strings.Contains(string(body2), "second reply") {
		t.Errorf("missing second-call reply in stream:\n%s", string(body2))
	}

	// Verify the second provider call carried the prior conversation.
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) != 2 {
		t.Fatalf("provider got %d calls, want 2", len(provider.requests))
	}
	secondMsgs := provider.requests[1].Messages
	// Expected (at minimum): user("hello"), assistant("first reply"), user("and again").
	if len(secondMsgs) < 3 {
		t.Fatalf("second call carried %d messages, want >=3: %+v", len(secondMsgs), secondMsgs)
	}
	// First message: user with "hello".
	if secondMsgs[0].Role != "user" || !containsText(secondMsgs[0].Content, "hello") {
		t.Errorf("first replayed message: %+v", secondMsgs[0])
	}
	// Some message in the middle: assistant with "first reply".
	var foundAsst bool
	for _, m := range secondMsgs[1 : len(secondMsgs)-1] {
		if m.Role == "assistant" && containsText(m.Content, "first reply") {
			foundAsst = true
		}
	}
	if !foundAsst {
		t.Errorf("missing assistant reply in replay: %+v", secondMsgs)
	}
	// Last message: user with "and again".
	last := secondMsgs[len(secondMsgs)-1]
	if last.Role != "user" || !containsText(last.Content, "and again") {
		t.Errorf("last message: %+v", last)
	}
}

// v0.3.2: two concurrent POSTs to the same session must serialize at the
// session level. The second is fast-failed with 409 / session_busy
// because blocking on an open SSE handler would hold the second HTTP
// connection for the full duration of the first run, and a second
// transcript replay overlapping the first would corrupt history.
func TestPerSessionLockRejectsConcurrentMessages(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	// Provider is non-blocking by default; the test swaps in a blocking
	// implementation after the seed call completes.
	provider := &callableProvider{}
	provider.call = func(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
		ch := make(chan providers.Event, 2)
		ch <- providers.Event{Type: providers.EventText, Text: "ok"}
		ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
		close(ch)
		return ch, nil
	}

	st, _ := storesqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()

	srv := New(cfg, &stubResolver{p: provider}, nil, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	// Seed: a fresh run to obtain a session id. Non-blocking.
	resp0, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	body0, _ := io.ReadAll(resp0.Body)
	resp0.Body.Close()
	sessionID := extractSessionID(string(body0))
	if sessionID == "" {
		t.Fatalf("no session id from seed call:\n%s", string(body0))
	}

	// Now swap in a blocking provider that holds until release2 is closed.
	// Signal entry via a closed channel so the test waits deterministically
	// rather than spinning on a length read.
	release2 := make(chan struct{})
	entered := make(chan struct{}, 1)
	provider.call = func(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		ch := make(chan providers.Event, 2)
		go func() {
			defer close(ch)
			<-release2
			ch <- providers.Event{Type: providers.EventText, Text: "ok"}
			ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
		}()
		return ch, nil
	}

	// Fire two concurrent POSTs to the same session.
	type result struct {
		status int
		body   string
	}
	first := make(chan result, 1)
	go func() {
		resp, err := http.Post(ts.URL+"/v1/sessions/"+sessionID+"/messages", "application/json", strings.NewReader(
			`{"segments":[{"role":"user","content":[{"type":"trusted-text","text":"q1"}]}]}`,
		))
		if err != nil {
			first <- result{status: -1, body: err.Error()}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		first <- result{status: resp.StatusCode, body: string(b)}
	}()

	// Wait deterministically for the first request to enter the provider
	// (and thus hold the session lock).
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release2)
		t.Fatal("first continuation never reached the provider")
	}

	// Second continuation while the first is mid-call.
	resp2, err := http.Post(ts.URL+"/v1/sessions/"+sessionID+"/messages", "application/json", strings.NewReader(
		`{"segments":[{"role":"user","content":[{"type":"trusted-text","text":"q2"}]}]}`,
	))
	if err != nil {
		close(release2)
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()

	if resp2.StatusCode != http.StatusConflict {
		close(release2)
		<-first
		t.Fatalf("second status = %d, want 409; body=%s", resp2.StatusCode, string(body2))
	}
	if !strings.Contains(string(body2), `"code":"session_busy"`) {
		close(release2)
		<-first
		t.Fatalf("second body missing session_busy code: %s", string(body2))
	}
	assertErrorEnvelope(t, body2, "session_busy", fmt.Sprintf("another request is in flight on session %q", sessionID))

	// Let the first complete, then verify a follow-up succeeds (lock released).
	close(release2)
	got := <-first
	if got.status != 200 {
		t.Fatalf("first call failed: status=%d body=%s", got.status, got.body)
	}

	resp3, err := http.Post(ts.URL+"/v1/sessions/"+sessionID+"/messages", "application/json", strings.NewReader(
		`{"segments":[{"role":"user","content":[{"type":"trusted-text","text":"q3"}]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != 200 {
		b, _ := io.ReadAll(resp3.Body)
		t.Fatalf("post-release status = %d, body=%s", resp3.StatusCode, string(b))
	}
}

// v0.3.2: the per-session lock must be scoped per-session, not global.
// Two concurrent POSTs to DIFFERENT sessions must both succeed.
func TestPerSessionLockDoesNotAffectOtherSessions(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	provider := &callableProvider{}
	provider.call = func(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
		ch := make(chan providers.Event, 2)
		ch <- providers.Event{Type: providers.EventText, Text: "ok"}
		ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
		close(ch)
		return ch, nil
	}

	st, _ := storesqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()

	srv := New(cfg, &stubResolver{p: provider}, nil, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	// Two fresh runs → two distinct session IDs.
	mkSession := func() string {
		resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
			`{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
		))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return extractSessionID(string(b))
	}
	s1, s2 := mkSession(), mkSession()
	if s1 == "" || s2 == "" || s1 == s2 {
		t.Fatalf("bad session ids: %q %q", s1, s2)
	}

	// Concurrent continuation on each — both must succeed.
	var wg sync.WaitGroup
	results := make([]int, 2)
	for i, sid := range []string{s1, s2} {
		wg.Add(1)
		go func(i int, sid string) {
			defer wg.Done()
			resp, err := http.Post(ts.URL+"/v1/sessions/"+sid+"/messages", "application/json", strings.NewReader(
				`{"segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`,
			))
			if err != nil {
				results[i] = -1
				return
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			results[i] = resp.StatusCode
		}(i, sid)
	}
	wg.Wait()
	for i, st := range results {
		if st != 200 {
			t.Errorf("session %d status = %d, want 200", i, st)
		}
	}
}

// v0.3.2 review fix: unknown session IDs must NOT grow sessionLocks.
// Previously trySessionLock ran before existence validation, so a caller
// spamming /v1/sessions/<random>/messages or /v1/runs with an unknown
// session_id could leak a *sync.Mutex per request indefinitely.
func TestUnknownSessionIDDoesNotGrowLockTable(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	st, _ := storesqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()

	provider := &stubProvider{events: []providers.Event{
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
	}}
	srv := New(cfg, &stubResolver{p: provider}, nil, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	// Hammer /messages with 50 unknown ids.
	for i := 0; i < 50; i++ {
		resp, err := http.Post(ts.URL+"/v1/sessions/s_unknown_"+fmt.Sprint(i)+"/messages", "application/json", strings.NewReader(
			`{"segments":[{"role":"user","content":[{"type":"trusted-text","text":"x"}]}]}`,
		))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("messages unknown #%d: status = %d, want 404", i, resp.StatusCode)
		}
	}

	// Hammer /runs with 50 unknown session_ids.
	for i := 0; i < 50; i++ {
		resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
			`{"agent":"default","session_id":"s_unknown_runs_`+fmt.Sprint(i)+`","segments":[{"role":"user","content":[{"type":"trusted-text","text":"x"}]}]}`,
		))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("runs unknown #%d: status = %d, want 404", i, resp.StatusCode)
		}
	}

	if got := srv.lockedSessionCount(); got != 0 {
		t.Fatalf("sessionLocks grew to %d entries from 100 unknown-id requests; want 0", got)
	}
}

// v0.3.2: handleRuns also takes the lock when SessionID is set.
// Reusing an explicit SessionID concurrently must fast-fail with 409.
func TestPerSessionLockAppliesToRunsWithSessionID(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	// Gate which call blocks by inspecting the request itself rather than
	// reading provider.requests' length racily. Calls whose user message
	// contains "BLOCK_HERE" hold until release is closed; everything else
	// completes immediately. entered signals first blocking entry.
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	provider := &callableProvider{}
	provider.call = func(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
		shouldBlock := requestContains(req, "BLOCK_HERE")
		if shouldBlock {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		ch := make(chan providers.Event, 2)
		go func() {
			defer close(ch)
			if shouldBlock {
				<-release
			}
			ch <- providers.Event{Type: providers.EventText, Text: "ok"}
			ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
		}()
		return ch, nil
	}

	st, _ := storesqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()

	srv := New(cfg, &stubResolver{p: provider}, nil, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	// Seed.
	resp0, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	body0, _ := io.ReadAll(resp0.Body)
	resp0.Body.Close()
	sessionID := extractSessionID(string(body0))
	if sessionID == "" {
		t.Fatalf("no session id from seed:\n%s", string(body0))
	}

	// Concurrent /v1/runs reusing the same session_id: first blocks; second 409s.
	first := make(chan int, 1)
	go func() {
		resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
			`{"agent":"default","session_id":"`+sessionID+`","segments":[{"role":"user","content":[{"type":"trusted-text","text":"q1 BLOCK_HERE"}]}]}`,
		))
		if err != nil {
			first <- -1
			return
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		first <- resp.StatusCode
	}()

	// Wait deterministically for the blocking call to enter the provider.
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("first run never reached provider")
	}

	resp2, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"default","session_id":"`+sessionID+`","segments":[{"role":"user","content":[{"type":"trusted-text","text":"q2"}]}]}`,
	))
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()

	if resp2.StatusCode != http.StatusConflict {
		close(release)
		<-first
		t.Fatalf("second status = %d, want 409; body=%s", resp2.StatusCode, string(body2))
	}
	if !strings.Contains(string(body2), `"code":"session_busy"`) {
		close(release)
		<-first
		t.Fatalf("second body missing session_busy: %s", string(body2))
	}
	assertErrorEnvelope(t, body2, "session_busy", fmt.Sprintf("another request is in flight on session %q", sessionID))
	close(release)
	if got := <-first; got != 200 {
		t.Errorf("first status = %d, want 200", got)
	}
}

// Per-agent default-deny invariant: an agent declared with no
// tools in YAML must see ZERO tools at the dispatcher,
// even though several built-ins are registered server-wide. The
// model's req.Tools should be empty. This is the security floor —
// turning off filterTools' empty-list early-return would silently
// expose every registered tool to every agent.
func TestAgentWithNoToolsSeesZeroTools(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			// Tools omitted — default-deny.
			"locked": {Model: "stub-model"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	provider := &callableProvider{}
	provider.call = func(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
		ch := make(chan providers.Event, 2)
		ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
		close(ch)
		return ch, nil
	}
	// Server-wide tool inventory has FakeTool registered — the agent
	// must NOT see it because its tools is empty.
	srv := New(cfg, &stubResolver{p: provider}, []tools.Tool{&fakeBuiltinTool{}}, concurrency.New(4, 4, time.Second), nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"locked","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) == 0 {
		t.Fatal("provider was never called")
	}
	if got := len(provider.requests[0].Tools); got != 0 {
		var names []string
		for _, ts := range provider.requests[0].Tools {
			names = append(names, ts.Name)
		}
		t.Errorf("agent with no tools saw %d tools (%v); want 0", got, names)
	}
}

// Asymmetric: an agent that DOES allow a tool sees it. Pairs with the
// previous test as the positive case — confirms the dispatcher is
// actually plumbed (so a "0 tools" pass isn't accidentally because the
// pipeline is broken).
func TestAgentWithExplicitAllowSeeTool(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"open": {Model: "stub-model", Tools: []string{"FakeTool"}},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	provider := &callableProvider{}
	provider.call = func(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
		ch := make(chan providers.Event, 2)
		ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
		close(ch)
		return ch, nil
	}
	srv := New(cfg, &stubResolver{p: provider}, []tools.Tool{&fakeBuiltinTool{}}, concurrency.New(4, 4, time.Second), nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"open","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) == 0 || len(provider.requests[0].Tools) != 1 {
		t.Fatalf("agent with FakeTool allowed should see 1 tool; got %d", len(provider.requests[0].Tools))
	}
	if provider.requests[0].Tools[0].Name != "FakeTool" {
		t.Errorf("tool name = %q, want FakeTool", provider.requests[0].Tools[0].Name)
	}
}

// Per-request host narrowing — empty array → deny all. The model
// invokes HTTP; the wrapped tool's allowlist is empty, so the call
// refuses BEFORE any DNS or dial. We inspect the tool_result text in
// the second provider call to confirm the refusal happened with the
// "not in allowlist" message (which only fires when the wrapped
// allowlist is what blocked the call).
func TestPerRequestAllowedHostsEmptyDeniesNetworkCalls(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"net": {Model: "stub-model", Tools: []string{"HTTP"}},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	provider := &callableProvider{}
	provider.call = func(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
		idx := len(provider.requests) - 1
		var evs []providers.Event
		switch idx {
		case 0:
			// First turn: emit a tool_call so the loop executes HTTP.
			evs = []providers.Event{
				{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{
					ID: "h1", Name: "HTTP",
					Input: json.RawMessage(`{"method":"GET","url":"https://operator.example/"}`),
				}},
				{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
			}
		default:
			// Second turn: just close out so the run finishes.
			evs = []providers.Event{
				{Type: providers.EventText, Text: "ok"},
				{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
			}
		}
		ch := make(chan providers.Event, len(evs))
		for _, e := range evs {
			ch <- e
		}
		close(ch)
		return ch, nil
	}

	// Register a real HTTP tool with operator's allowlist permitting
	// operator.example. Without per-request narrowing the call would
	// attempt to dial (and fail with DNS NXDOMAIN, not a refusal).
	httpTool := &builtin.HTTP{HostAllowlist: []string{"operator.example"}}
	srv := New(cfg, &stubResolver{p: provider}, []tools.Tool{httpTool}, concurrency.New(4, 4, time.Second), nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	// allowed_hosts: [] → deny-all narrowing. The wrapped HTTP tool
	// has an empty allowlist, so even operator.example is refused.
	body := `{"agent":"net","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}],"allowed_hosts":[]}`
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) < 2 {
		t.Fatalf("provider got %d calls, want >=2 (tool_use + continuation)", len(provider.requests))
	}
	// The second call's messages must include a tool_result whose Text
	// reflects the empty-allowlist refusal.
	contMsgs := provider.requests[1].Messages
	var toolResult string
	for _, m := range contMsgs {
		for _, c := range m.Content {
			if c.Type == "tool_result" {
				toolResult = c.Text
			}
		}
	}
	if toolResult == "" {
		t.Fatalf("no tool_result in second call's messages: %s", describeMessages(contMsgs))
	}
	if !strings.Contains(toolResult, "empty host allowlist") && !strings.Contains(toolResult, "not in allowlist") {
		t.Errorf("tool_result didn't show allowlist refusal: %q", toolResult)
	}
}

// Conversely: nil allowed_hosts (omitted from request) → operator's
// list applies. The same scenario as above but with allowed_hosts
// missing should reach the dial layer (and fail with a DNS error,
// distinct from the allowlist message).
func TestPerRequestAllowedHostsNilLeavesOperatorListIntact(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"net": {Model: "stub-model", Tools: []string{"HTTP"}},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	provider := &callableProvider{}
	provider.call = func(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
		idx := len(provider.requests) - 1
		var evs []providers.Event
		switch idx {
		case 0:
			evs = []providers.Event{
				{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{
					ID: "h1", Name: "HTTP",
					Input: json.RawMessage(`{"method":"GET","url":"https://operator.example/"}`),
				}},
				{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
			}
		default:
			evs = []providers.Event{
				{Type: providers.EventText, Text: "ok"},
				{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
			}
		}
		ch := make(chan providers.Event, len(evs))
		for _, e := range evs {
			ch <- e
		}
		close(ch)
		return ch, nil
	}

	httpTool := &builtin.HTTP{HostAllowlist: []string{"operator.example"}}
	srv := New(cfg, &stubResolver{p: provider}, []tools.Tool{httpTool}, concurrency.New(4, 4, time.Second), nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	// allowed_hosts omitted → operator's list applies; URL passes
	// hostAllowed and proceeds to the dial (which fails with DNS).
	body := `{"agent":"net","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) < 2 {
		t.Fatalf("provider got %d calls, want >=2", len(provider.requests))
	}
	var toolResult string
	for _, m := range provider.requests[1].Messages {
		for _, c := range m.Content {
			if c.Type == "tool_result" {
				toolResult = c.Text
			}
		}
	}
	if toolResult == "" {
		t.Fatal("no tool_result in second call's messages")
	}
	// Negative: should NOT be the empty-allowlist message — caller's
	// nil allowed_hosts means no narrowing, so the operator's
	// [operator.example] applies and the call passes hostAllowed.
	if strings.Contains(toolResult, "empty host allowlist") {
		t.Errorf("nil allowed_hosts should NOT trigger empty-allowlist refusal; got %q", toolResult)
	}
	// Positive: the result must include "request:" — the only error
	// path that prefix appears on (httptool.go's "request: " + err)
	// fires AFTER hostAllowed accepts and dialContext starts dialing.
	// Without this assertion a future regression that rejects in some
	// other way would still pass the negative check.
	if !strings.Contains(toolResult, "request:") {
		t.Errorf("tool_result should contain 'request:' (proves call reached dial layer); got %q", toolResult)
	}
}

// callableProvider lets a test inject a Call function. Reuses stubProvider's
// ID/Capabilities trivially.
type callableProvider struct {
	call     func(context.Context, providers.Request) (<-chan providers.Event, error)
	requests []providers.Request
	mu       sync.Mutex
}

func (c *callableProvider) ID() string                    { return "stub" }
func (c *callableProvider) Probe(_ context.Context) error { return nil }
func (c *callableProvider) ListModels(_ context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (c *callableProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (c *callableProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	c.mu.Lock()
	c.requests = append(c.requests, req)
	c.mu.Unlock()
	return c.call(ctx, req)
}

func containsText(blocks []providers.ContentBlock, want string) bool {
	for _, b := range blocks {
		if b.Type == "text" && strings.Contains(b.Text, want) {
			return true
		}
	}
	return false
}

// requestContains scans the request's user messages for a marker string.
// Tests use this to gate per-call behaviour deterministically (instead of
// reading provider.requests' length, which races with concurrent appends).
func requestContains(req providers.Request, marker string) bool {
	for _, m := range req.Messages {
		if m.Role != "user" {
			continue
		}
		if containsText(m.Content, marker) {
			return true
		}
	}
	return false
}

// Regression: replay must reconstruct messages in valid Anthropic/OpenAI
// order even when the original run had tool calls. The bug was that
// "usage" was treated as a flush boundary, but the loop emits usage BEFORE
// tool_result within an iteration — so a multi-iteration tool-call run
// would replay as [user, assistant(text+tool_use), assistant(text), user(tool_result)],
// which both providers 400 on (two assistant turns back-to-back, tool_result
// orphaned from its tool_use).
//
// Correct shape: [user, assistant(tool_use), user(tool_result), assistant(text), user(new)].
func TestMessagesEndpointReplaysToolCallsCorrectly(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model", Tools: []string{"FakeTool"}},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	// Provider call sequence:
	//   call 0: emit tool_call → done(stop=tool_use)   ← loop will execute the tool
	//   call 1: emit text "thanks" → done(stop=end_turn)
	//   call 2: continuation → emit "second reply" → done(stop=end_turn)
	provider := &callableProvider{}
	provider.call = func(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
		idx := len(provider.requests) - 1
		var evs []providers.Event
		switch idx {
		case 0:
			evs = []providers.Event{
				{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{
					ID: "call_a", Name: "FakeTool", Input: json.RawMessage(`{}`),
				}},
				{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
			}
		case 1:
			evs = []providers.Event{
				{Type: providers.EventText, Text: "thanks"},
				{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
			}
		default:
			evs = []providers.Event{
				{Type: providers.EventText, Text: "second"},
				{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
			}
		}
		ch := make(chan providers.Event, len(evs))
		for _, e := range evs {
			ch <- e
		}
		close(ch)
		return ch, nil
	}

	// Wire a real Read-tool-style stub that always succeeds with "TOOL OK".
	type fakeTool struct{}
	st, _ := storesqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()
	srv := New(cfg, &stubResolver{p: provider}, []tools.Tool{&fakeBuiltinTool{}}, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	_ = fakeTool{} // keep the named type referenced

	// First run — uses the tool.
	resp, _ := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"default","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hello"}]}],"tools":["FakeTool"]}`,
	))
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	sessionID := extractSessionID(string(body))
	if sessionID == "" {
		t.Fatalf("no session id from first run:\n%s", string(body))
	}

	// Continuation. Provider call 2 receives the replayed history.
	resp2, _ := http.Post(ts.URL+"/v1/sessions/"+sessionID+"/messages", "application/json", strings.NewReader(
		`{"segments":[{"role":"user","content":[{"type":"trusted-text","text":"more"}]}]}`,
	))
	io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) < 3 {
		t.Fatalf("provider got %d calls, want >=3", len(provider.requests))
	}
	contMsgs := provider.requests[2].Messages
	// Must be: user(hello), assistant(tool_use call_a), user(tool_result call_a), assistant(thanks), user(more)
	if len(contMsgs) != 5 {
		t.Fatalf("continuation messages = %d, want 5; got: %s", len(contMsgs), describeMessages(contMsgs))
	}
	checks := []struct {
		role    string
		hasType string
		text    string
	}{
		{"user", "text", "hello"},
		{"assistant", "tool_use", ""},
		{"user", "tool_result", ""},
		{"assistant", "text", "thanks"},
		{"user", "text", "more"},
	}
	for i, want := range checks {
		got := contMsgs[i]
		if got.Role != want.role {
			t.Errorf("msg %d: role = %q, want %q. full sequence:\n%s", i, got.Role, want.role, describeMessages(contMsgs))
			break
		}
		var found bool
		for _, c := range got.Content {
			if c.Type == want.hasType {
				found = true
				if want.text != "" && c.Text != want.text {
					t.Errorf("msg %d: text = %q, want %q", i, c.Text, want.text)
				}
				break
			}
		}
		if !found {
			t.Errorf("msg %d: no content block of type %q. full sequence:\n%s", i, want.hasType, describeMessages(contMsgs))
		}
	}
}

func describeMessages(msgs []providers.Message) string {
	var b strings.Builder
	for i, m := range msgs {
		fmt.Fprintf(&b, "  [%d] %s: ", i, m.Role)
		for _, c := range m.Content {
			fmt.Fprintf(&b, "(%s ", c.Type)
			if c.Text != "" {
				fmt.Fprintf(&b, "text=%q ", c.Text)
			}
			if c.ToolName != "" {
				fmt.Fprintf(&b, "name=%s ", c.ToolName)
			}
			if c.ToolUseID != "" {
				fmt.Fprintf(&b, "id=%s ", c.ToolUseID)
			}
			b.WriteString(") ")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// fakeBuiltinTool is a Read-shaped tool that always succeeds, for the
// continuation+tool-replay test. Lives next to that test only.
type fakeBuiltinTool struct{}

func (fakeBuiltinTool) Name() string                 { return "FakeTool" }
func (fakeBuiltinTool) Description() string          { return "succeeds" }
func (fakeBuiltinTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (fakeBuiltinTool) Execute(ctx context.Context, in json.RawMessage) (tools.Result, error) {
	return tools.Result{Text: "TOOL OK"}, nil
}

// Regression: continuation against an unknown session returns 404.
func TestMessagesEndpoint404OnUnknownSession(t *testing.T) {
	cfg := &config.Config{
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	st, _ := storesqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	defer st.Close()
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/sessions/s_nope/messages", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
}

// extractSessionID pulls the session_id payload from the first SSE frame
// whose event-name is "session". Returns "" if not found.
func extractSessionID(body string) string {
	const marker = "event: session\ndata: "
	i := strings.Index(body, marker)
	if i < 0 {
		return ""
	}
	tail := body[i+len(marker):]
	end := strings.Index(tail, "\n")
	if end < 0 {
		return ""
	}
	// data is JSON: {"type":"session","text":"s_..."}
	var ev struct{ Text string }
	_ = json.Unmarshal([]byte(tail[:end]), &ev)
	return ev.Text
}

// readEvents parses SSE frames and returns the event-type per frame in order.
// sseFrame is one parsed SSE frame: event type + decoded JSON data.
type sseFrame struct {
	Event string
	Data  map[string]any
}

func readFrames(t *testing.T, r io.Reader) []sseFrame {
	t.Helper()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	var frames []sseFrame
	var current sseFrame
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if current.Event != "" {
				frames = append(frames, current)
				current = sseFrame{}
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			current.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
		if strings.HasPrefix(line, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			_ = json.Unmarshal([]byte(payload), &current.Data)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scanner: %v", err)
	}
	if current.Event != "" {
		frames = append(frames, current)
	}
	return frames
}

func readEvents(t *testing.T, r io.Reader) []string {
	t.Helper()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	var types []string
	var current string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if current != "" {
				types = append(types, current)
				current = ""
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			current = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scanner: %v", err)
	}
	if current != "" {
		types = append(types, current)
	}
	return types
}

// TestRunRequest_UserBearerValidation guards the v0.8.x per-run MCP
// bearer charset and length check at the HTTP boundary. Charset:
// [A-Za-z0-9._\-+/=], length 16..512. Empty string is accepted
// (backwards compat — static-bearer setups omit the field).
func TestRunRequest_UserBearerValidation(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"default": {Model: "stub-model", Tools: []string{"Read"}},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	cfg.Env.AuthToken = ""
	provider := &stubProvider{events: []providers.Event{
		{Type: providers.EventText, Text: "ok"},
		{Type: providers.EventDone, StopReason: "end_turn"},
	}}
	sem := concurrency.New(4, 4, 100*time.Millisecond)
	srv := New(cfg, &stubResolver{p: provider}, []tools.Tool{}, sem, nil)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	valid16 := strings.Repeat("a", 16)
	valid512 := strings.Repeat("a", 512)
	cases := []struct {
		name       string
		userBearer string
		want400    bool
	}{
		{"empty_omitted_OK", "", false},
		{"valid_16_char", valid16, false},
		{"valid_512_char", valid512, false},
		{"valid_jwt_shape", "eyJhbGciOi.payload-part.signature_part", false},
		{"valid_with_slash_plus_eq", "abc+def/ghi=ABC=", false},
		{"too_short_15", strings.Repeat("a", 15), true},
		{"too_long_513", strings.Repeat("a", 513), true},
		{"illegal_space", "valid_token_with space_inside", true},
		{"illegal_exclaim", "token!!!!!!!!!!!!!!!!", true},
		{"illegal_unicode", "тест" + strings.Repeat("a", 12), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(
				`{"agent":"default","user_bearer":%q,"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
				tc.userBearer,
			)
			resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			defer resp.Body.Close()
			gotBad := resp.StatusCode == http.StatusBadRequest
			if gotBad != tc.want400 {
				slurp, _ := io.ReadAll(resp.Body)
				t.Errorf("status=%d want400=%v body=%s", resp.StatusCode, tc.want400, slurp)
				return
			}
			if tc.want400 {
				slurp, _ := io.ReadAll(resp.Body)
				if !strings.Contains(string(slurp), "user_bearer") {
					t.Errorf("400 body should mention user_bearer, got %q", slurp)
				}
			}
		})
	}
}

// TestLookupAgent_FallsThroughToSubstrate pins the v0.8.22 fall-through:
// agents registered via the substrate (POST /v1/_agentdef → agent_defs +
// agent_def_active) must be resolvable by `lookupAgent` even though
// the historical `dynamic_agents` path is empty. Without the third
// tier in lookupAgent, JobEmber-style callers that only push through
// the substrate get an "unknown agent" 400 on /v1/runs even though
// `agentDef({op:"list"})` confirms the row exists.
func TestLookupAgent_FallsThroughToSubstrate(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		// Empty cfg.Agents — the substrate is the only registry.
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), st)
	ctx := context.Background()

	// Insert directly into agent_defs + agent_def_active, mirroring
	// what /v1/_agentdef create+promote does.
	defJSON, _ := json.Marshal(map[string]any{
		"system_prompt": "be brief",
		"tools":         []string{"Read"},
		"model":         "stub-model",
	})
	row := store.AgentDefRow{
		DefID:      "def_test_substrate",
		Name:       "substrate-only-agent",
		Definition: defJSON,
	}
	if _, err := st.AgentDefCreate(ctx, row); err != nil {
		t.Fatalf("AgentDefCreate: %v", err)
	}
	if err := st.AgentDefSetActive(ctx, "", "substrate-only-agent", "def_test_substrate", "a_test", store.DefPromoter{}); err != nil {
		t.Fatalf("AgentDefSetActive: %v", err)
	}

	// Before this PR, lookupAgent only consulted dynamic_agents (empty)
	// and returned (zero, false). After this PR it falls through to
	// AgentDefGetActive and resolves.
	def, ok := srv.lookupAgent(ctx, "", "substrate-only-agent")
	if !ok {
		t.Fatal("lookupAgent returned ok=false; expected substrate fall-through to resolve the agent")
	}
	if def.SystemPrompt != "be brief" {
		t.Errorf("SystemPrompt = %q, want %q", def.SystemPrompt, "be brief")
	}
	// The stored tools, plus the Context default every agent gets unless it
	// sets disable_context (applied at resolve time, as config load does).
	if strings.Join(def.Tools, ",") != "Read,Context" {
		t.Errorf("Tools = %v, want [Read Context]", def.Tools)
	}
}

// TestLookupAgent_DynamicAgentsStillWins preserves backwards
// compatibility: the legacy RegisterAgent → DynamicAgentUpsert path
// must keep resolving. If a name happens to exist in BOTH dynamic_agents
// AND agent_def_active, dynamic_agents wins (older code path; would
// only happen during a transition where both paths get used).
func TestLookupAgent_DynamicAgentsStillWins(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), st)
	ctx := context.Background()

	// The legacy RegisterAgent path stores json.Marshal(config.AgentDef{...})
	// which, because config.AgentDef has no json tags, serializes with
	// Go field names (PascalCase). Mirror that exactly so the
	// dynamic-path branch unmarshals correctly.
	dynDefJSON, _ := json.Marshal(config.AgentDef{
		SystemPrompt: "dynamic wins",
		Tools:        []string{"Bash"},
	})
	if err := st.DynamicAgentUpsert(ctx, store.DynamicAgent{
		Name:       "shared-name",
		Definition: dynDefJSON,
		CreatedAt:  time.Now(),
	}); err != nil {
		t.Fatalf("DynamicAgentUpsert: %v", err)
	}
	substrateDefJSON, _ := json.Marshal(map[string]any{
		"system_prompt": "substrate loses tie",
		"tools":         []string{"Read"},
	})
	if _, err := st.AgentDefCreate(ctx, store.AgentDefRow{
		DefID:      "def_shared",
		Name:       "shared-name",
		Definition: substrateDefJSON,
	}); err != nil {
		t.Fatalf("AgentDefCreate: %v", err)
	}
	if err := st.AgentDefSetActive(ctx, "", "shared-name", "def_shared", "a_test", store.DefPromoter{}); err != nil {
		t.Fatalf("AgentDefSetActive: %v", err)
	}

	def, ok := srv.lookupAgent(ctx, "", "shared-name")
	if !ok {
		t.Fatal("lookupAgent returned ok=false; want ok=true")
	}
	if def.SystemPrompt != "dynamic wins" {
		t.Errorf("SystemPrompt = %q, want %q (dynamic_agents must beat substrate when both have a row)", def.SystemPrompt, "dynamic wins")
	}
}

// TestLookupAgent_SystemPromptBaseSetFromSubstrate pins the v0.8.22
// SystemPromptBase normalisation invariant: an agent resolved from the
// substrate (agent_def_active) MUST have SystemPromptBase populated to
// equal SystemPrompt at lookup time. Without this, resolveSkillBodiesForRun
// rebuilds from an empty base and the agent's own body is silently
// dropped when any skill bundles in — only the skill text reaches the
// model. Repro of the production bug: ats-filter (which declares
// skills: ["position-relevance-filtering"]) stopped knowing to call
// mcp__jobs__getAgentContext because its body was replaced by the skill.
func TestLookupAgent_SystemPromptBaseSetFromSubstrate(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), st)
	ctx := context.Background()

	const agentBody = "You are ats-filter. First call mcp__jobs__getAgentContext, then score."
	defJSON, _ := json.Marshal(map[string]any{
		"system_prompt": agentBody,
		"tools":         []string{"mcp__jobs__getAgentContext", "Skill"},
		"skills":        []string{"position-relevance-filtering"},
	})
	if _, err := st.AgentDefCreate(ctx, store.AgentDefRow{
		DefID: "def_substrate_ats", Name: "ats-filter", Definition: defJSON,
	}); err != nil {
		t.Fatalf("AgentDefCreate: %v", err)
	}
	if err := st.AgentDefSetActive(ctx, "", "ats-filter", "def_substrate_ats", "a_test", store.DefPromoter{}); err != nil {
		t.Fatalf("AgentDefSetActive: %v", err)
	}

	def, ok := srv.lookupAgent(ctx, "", "ats-filter")
	if !ok {
		t.Fatal("lookupAgent returned ok=false")
	}
	if def.SystemPrompt != agentBody {
		t.Errorf("SystemPrompt = %q, want agent body", def.SystemPrompt)
	}
	// THE invariant this test exists to pin.
	if def.SystemPromptBase != agentBody {
		t.Errorf("SystemPromptBase = %q, want it set to SystemPrompt %q so resolveSkillBodiesForRun rebuilds from the agent's actual body, not an empty string", def.SystemPromptBase, agentBody)
	}
}

// TestLookupAgent_ResolvesExplicitTenantWithoutPrincipalOnCtx — RFC N
// FIX 2 regression. A non-HTTP-principal spawn surface (A2A / scheduler /
// webhook / MCP spawn_run / gRPC-legacy) computes the run's authoritative
// tenant as effectiveTenantID and passes it EXPLICITLY to lookupAgent,
// with NO auth.Principal on ctx and WithRunIdentity not yet stamped. The
// entry agent MUST resolve at the run's tenant T, not at "".
//
// Pre-fix, lookupAgent derived the tenant from tenantFromCtx(ctx) which —
// with no principal and no RunIdentity — returns "", so the entry agent
// resolved at the SHARED tenant while memory + sub-agents used T. This
// test fails on the unfixed signature (it wouldn't compile against the
// old ctx-only lookupAgent, and semantically would resolve "" not T).
func TestLookupAgent_ResolvesExplicitTenantWithoutPrincipalOnCtx(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), st)
	ctx := context.Background() // NO principal, NO RunIdentity (A2A/scheduler shape)

	// Seed "report-agent" ONLY under tenant "acme" — not the shared "" tenant.
	defJSON, _ := json.Marshal(map[string]any{
		"system_prompt": "acme tenant body",
		"tools":         []string{"Read"},
	})
	if _, err := st.AgentDefCreate(ctx, store.AgentDefRow{
		DefID: "def_acme_report", Name: "report-agent", Definition: defJSON, TenantID: "acme",
	}); err != nil {
		t.Fatalf("AgentDefCreate: %v", err)
	}
	if err := st.AgentDefSetActive(ctx, "acme", "report-agent", "def_acme_report", "a_test", store.DefPromoter{}); err != nil {
		t.Fatalf("AgentDefSetActive: %v", err)
	}

	// Explicit tenant "acme" resolves the acme-only agent.
	def, ok := srv.lookupAgent(ctx, "acme", "report-agent")
	if !ok {
		t.Fatal("lookupAgent(acme) returned ok=false; the run's authoritative tenant must resolve its own agent even with no principal/RunIdentity on ctx")
	}
	if def.SystemPrompt != "acme tenant body" {
		t.Errorf("SystemPrompt = %q, want acme tenant body", def.SystemPrompt)
	}

	// The same name resolved at the SHARED tenant "" must NOT find it —
	// proving the tenant argument (not a ctx default) is what selects the row.
	if _, ok := srv.lookupAgent(ctx, "", "report-agent"); ok {
		t.Error("lookupAgent(\"\") resolved an acme-only agent; tenant isolation breached")
	}
}

// TestLookupAgent_SystemPromptBaseSetFromDynamic mirrors the substrate
// invariant for the legacy dynamic_agents path. Same gap, same fix.
// Documented as defensive because the bug never surfaced in production
// — historical dynamic_agents callers didn't declare skills: — but
// the invariant should hold uniformly across both runtime paths.
func TestLookupAgent_SystemPromptBaseSetFromDynamic(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1},
	}
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), st)
	ctx := context.Background()

	const agentBody = "You are a legacy dynamic agent. Body must survive."
	defJSON, _ := json.Marshal(config.AgentDef{
		SystemPrompt: agentBody,
		Tools:        []string{"Skill"},
		Skills:       []string{"some-skill"},
	})
	if err := st.DynamicAgentUpsert(ctx, store.DynamicAgent{
		Name: "legacy-with-skills", Definition: defJSON, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("DynamicAgentUpsert: %v", err)
	}

	def, ok := srv.lookupAgent(ctx, "", "legacy-with-skills")
	if !ok {
		t.Fatal("lookupAgent returned ok=false")
	}
	if def.SystemPromptBase != agentBody {
		t.Errorf("SystemPromptBase = %q, want %q", def.SystemPromptBase, agentBody)
	}
}

// TestLookupAgent_PreservesNonEmptySystemPromptBase confirms the
// normalisation is non-destructive: when an upstream caller already
// populated SystemPromptBase (the static-cfg path via resolveSkills),
// the normaliser MUST NOT overwrite it. Pins the "fill only when empty"
// semantic so a future refactor that flips the order doesn't silently
// regress the static-config invariant.
func TestLookupAgent_PreservesNonEmptySystemPromptBase(t *testing.T) {
	d := &config.AgentDef{SystemPrompt: "rebuilt prompt", SystemPromptBase: "original base"}
	lookup.NormalizeAgentDef(d)
	if d.SystemPromptBase != "original base" {
		t.Errorf("SystemPromptBase overwritten: got %q, want %q", d.SystemPromptBase, "original base")
	}
}
