package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// fakeRunner records the RunInput it was driven with and invokes
// OnRegistered so the async-spawn path returns a run id.
type fakeRunner struct {
	mu      sync.Mutex
	lastIn  runner.RunInput
	called  bool
	runErr  error // when set, returned BEFORE OnRegistered (setup-error path)
	runID   string
	agentID string
}

func (f *fakeRunner) RunOnce(ctx context.Context, in runner.RunInput, cb runner.RunCallbacks) error {
	f.mu.Lock()
	f.lastIn = in
	f.called = true
	f.mu.Unlock()
	if f.runErr != nil {
		return f.runErr // setup-time failure: return before OnRegistered
	}
	if cb.OnRegistered != nil {
		cb.OnRegistered(f.agentID, f.runID, "sess-1", "")
	}
	return nil
}

func (f *fakeRunner) input() runner.RunInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastIn
}

// reset clears the "was called" flag so a later spawn is independently
// observable (used to prove a replay does NOT spawn a second run).
func (f *fakeRunner) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called = false
}

// wasCalled reads the flag under the lock (race-clean alongside RunOnce).
func (f *fakeRunner) wasCalled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.called
}

// fakePublisher records channel publishes.
type fakePublisher struct {
	mu       sync.Mutex
	channel  string
	tenantID string
	payload  json.RawMessage
	called   bool
}

func (p *fakePublisher) Publish(ctx context.Context, channel, tenantID string, scope store.MemoryScope, scopeID string,
	payload json.RawMessage, deliverAt time.Time, publishedByUserID string, maxMessages, defaultTTLSeconds int,
) (store.ChannelMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.channel = channel
	p.tenantID = tenantID
	p.payload = payload
	p.called = true
	return store.ChannelMessage{ID: "msg-1"}, nil
}

func (p *fakePublisher) PublishNow(ctx context.Context, channel, tenantID string, scope store.MemoryScope, scopeID string,
	payload json.RawMessage, publishedByUserID string, maxMessages, defaultTTLSeconds int,
) (store.ChannelMessage, error) {
	return p.Publish(ctx, channel, tenantID, scope, scopeID, payload, time.Time{}, publishedByUserID, maxMessages, defaultTTLSeconds)
}

// newTestReceiver wires a Receiver against a yaml-only config (no store),
// a fixed clock, and a map-backed getenv.
func newTestReceiver(t *testing.T, webhooks map[string]config.Webhook, fr runner.Runner, fp *fakePublisher, env map[string]string, allow []string, now time.Time) *Receiver {
	t.Helper()
	cfg := &config.Config{Webhooks: webhooks}
	al := make(map[string]bool, len(allow))
	for _, n := range allow {
		al[n] = true
	}
	d := Deps{
		Cfg:          cfg,
		Runner:       fr,
		EnvAllowlist: al,
		Now:          fixedClock(now),
		Getenv:       mapGetenv(env),
	}
	if fp != nil {
		d.Publisher = fp
	}
	return New(d)
}

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

func doPost(rec *Receiver, name string, body []byte, hdr http.Header) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	rec.Mount(mux)
	req := httptest.NewRequest(http.MethodPost, "/v1/_webhooks/"+name, bytesReader(body))
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestReceiver_SpawnMode_ValidGitHubSig_Builds202AndRunInput(t *testing.T) {
	secret := "shhh"
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"goal":"do the thing","user":"u-9","tok":"payload-cred"}`)

	wh := config.Webhook{
		Enabled:                true,
		Delivery:               "spawn",
		Agent:                  "researcher",
		Auth:                   config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"},
		UserCredentialsFromEnv: map[string]string{"API_KEY": "ENV_CRED", "TOK": "ENV_TOK"},
		PayloadMapping: map[string]string{
			"goal":                 "$.goal",
			"user_id":              "$.user",
			"user_credentials.TOK": "$.tok",
		},
	}
	fr := &fakeRunner{runID: "run-1", agentID: "agent-1"}
	env := map[string]string{"WH_SECRET": secret, "ENV_CRED": "env-api-key", "ENV_TOK": "env-tok-value"}
	rec := newTestReceiver(t, map[string]config.Webhook{"gh": wh}, fr, nil, env, []string{"WH_SECRET", "ENV_CRED", "ENV_TOK"}, now)

	h := http.Header{}
	h.Set("X-Hub-Signature-256", githubSig(secret, body))
	w := doPost(rec, "gh", body, h)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if !fr.called {
		t.Fatal("runner was not invoked")
	}
	in := fr.input()
	if in.Agent != "researcher" {
		t.Errorf("agent = %q, want researcher", in.Agent)
	}
	if in.UserID != "u-9" {
		t.Errorf("user_id = %q, want u-9", in.UserID)
	}
	// The goal is external webhook payload → untrusted-block (fenced in
	// <untrusted> tags by the loop), NOT trusted-text. This is the
	// prompt-injection boundary for webhook-triggered runs.
	if len(in.Segments) != 1 || len(in.Segments[0].Content) != 1 ||
		in.Segments[0].Content[0].Text != "do the thing" ||
		in.Segments[0].Content[0].Type != "untrusted-block" ||
		in.Segments[0].Content[0].Kind != "webhook_payload" {
		t.Errorf("segment not built from mapped goal as untrusted-block: %+v", in.Segments)
	}
	// Env-resolved credential survives.
	if in.UserCredentials["API_KEY"] != "env-api-key" {
		t.Errorf("API_KEY cred = %q, want env-api-key", in.UserCredentials["API_KEY"])
	}
	// Payload overlay WINS over env for the same key.
	if in.UserCredentials["TOK"] != "payload-cred" {
		t.Errorf("TOK cred = %q, want payload-cred (payload wins)", in.UserCredentials["TOK"])
	}
}

func TestReceiver_TamperedBody_404(t *testing.T) {
	secret := "shhh"
	now := time.Unix(1_700_000_000, 0)
	signed := []byte(`{"goal":"a"}`)
	tampered := []byte(`{"goal":"b"}`)
	wh := config.Webhook{Enabled: true, Delivery: "spawn", Agent: "x",
		Auth: config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"}}
	fr := &fakeRunner{runID: "r", agentID: "a"}
	rec := newTestReceiver(t, map[string]config.Webhook{"gh": wh}, fr, nil, map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, now)

	h := http.Header{}
	h.Set("X-Hub-Signature-256", githubSig(secret, signed))
	w := doPost(rec, "gh", tampered, h)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if fr.called {
		t.Fatal("runner invoked on bad signature")
	}
}

// A replayed valid delivery (same delivery id, within the dedup TTL) is an
// idempotent re-send, NOT an auth failure — it is only reachable after the
// signature already verified. It must respond 200 + deduped:true (the
// GitHub/Stripe redelivery contract), and must NOT spawn a second run.
func TestReceiver_ReplayWithinTTL_IdempotentAck(t *testing.T) {
	secret := "shhh"
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"goal":"a"}`)
	wh := config.Webhook{Enabled: true, Delivery: "spawn", Agent: "x",
		Auth: config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET", DeliveryIDHeader: "X-Delivery"}}
	fr := &fakeRunner{runID: "r", agentID: "a"}
	rec := newTestReceiver(t, map[string]config.Webhook{"gh": wh}, fr, nil, map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, now)

	h := http.Header{}
	h.Set("X-Hub-Signature-256", githubSig(secret, body))
	h.Set("X-Delivery", "dup-1")

	if w := doPost(rec, "gh", body, h); w.Code != http.StatusAccepted {
		t.Fatalf("first delivery status = %d, want 202", w.Code)
	}
	fr.reset() // forget the first run so a second spawn would be observable

	w := doPost(rec, "gh", body, h)
	if w.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200 (idempotent ack)", w.Code)
	}
	var got map[string]string
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got["deduped"] != "true" {
		t.Errorf("replay deduped = %q, want true", got["deduped"])
	}
	if fr.wasCalled() {
		t.Error("replay spawned a second run — dedup did not suppress it")
	}
}

func TestReceiver_UnresolvableSecret_503(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"goal":"a"}`)
	wh := config.Webhook{Enabled: true, Delivery: "spawn", Agent: "x",
		Auth: config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"}}
	fr := &fakeRunner{runID: "r", agentID: "a"}
	// WH_SECRET NOT in allowlist.
	rec := newTestReceiver(t, map[string]config.Webhook{"gh": wh}, fr, nil, map[string]string{"WH_SECRET": "shhh"}, []string{}, now)

	h := http.Header{}
	h.Set("X-Hub-Signature-256", githubSig("shhh", body))
	w := doPost(rec, "gh", body, h)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	var got map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if len(got) != 1 || got["error"] != "unavailable" {
		t.Errorf("body = %v, want only error=unavailable", got)
	}
}

func TestReceiver_RateLimited_429WithRetryAfter(t *testing.T) {
	secret := "shhh"
	now := time.Unix(1_700_000_000, 0)
	wh := config.Webhook{Enabled: true, Delivery: "spawn", Agent: "x",
		Auth:      config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"},
		RateLimit: config.WebhookRateLimit{RequestsPerMinute: 60, Burst: 1}}
	fr := &fakeRunner{runID: "r", agentID: "a"}
	rec := newTestReceiver(t, map[string]config.Webhook{"gh": wh}, fr, nil, map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, now)

	// Distinct bodies so dedup doesn't intercept the second request first.
	mk := func(i string) (*http.Header, []byte) {
		b := []byte(`{"goal":"` + i + `"}`)
		h := http.Header{}
		h.Set("X-Hub-Signature-256", githubSig(secret, b))
		return &h, b
	}
	h1, b1 := mk("one")
	if w := doPost(rec, "gh", b1, *h1); w.Code != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202", w.Code)
	}
	h2, b2 := mk("two")
	w := doPost(rec, "gh", b2, *h2)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("missing Retry-After header on 429")
	}
}

func TestReceiver_ChannelMode_PublishesRawPayload(t *testing.T) {
	secret := "shhh"
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"event":"ping"}`)
	wh := config.Webhook{Enabled: true, Delivery: "channel", Channel: "_system/ingress",
		Auth: config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"}}
	fp := &fakePublisher{}
	rec := newTestReceiver(t, map[string]config.Webhook{"ch": wh}, &fakeRunner{}, fp, map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, now)

	h := http.Header{}
	h.Set("X-Hub-Signature-256", githubSig(secret, body))
	w := doPost(rec, "ch", body, h)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if !fp.called {
		t.Fatal("publisher not invoked")
	}
	if fp.channel != "_system/ingress" {
		t.Errorf("channel = %q, want _system/ingress", fp.channel)
	}
	if string(fp.payload) != string(body) {
		t.Errorf("payload = %s, want raw body %s", fp.payload, body)
	}
}

func TestReceiver_UnknownWebhook_404(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	rec := newTestReceiver(t, map[string]config.Webhook{}, &fakeRunner{}, nil, nil, nil, now)
	w := doPost(rec, "nope", []byte(`{}`), http.Header{})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

// TestReceiver_URLTenantRoute_ThreadsTenant pins RFC N's two inbound routes:
// POST /v1/_webhooks/{tenant}/{name} resolves the webhook under the
// URL-derived tenant; the bare-root POST /v1/_webhooks/{name} resolves under
// the shared "" tenant only. Asserts the tenant the receiver threads into the
// resolver (the store records every queried tenant) rather than the delivery
// outcome — both routes 404 here since the stub has no def, but the
// tenant they query differs. Before the fix there was no tenant-prefixed
// route at all (it would 405/404-route-miss).
func TestReceiver_URLTenantRoute_ThreadsTenant(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	post := func(path string) []string {
		st := &fakeWebhookStore{}
		rec := newTestReceiverWithStore(t, nil, nil, st, nil, nil, now)
		mux := http.NewServeMux()
		rec.Mount(mux)
		req := httptest.NewRequest(http.MethodPost, path, bytesReader([]byte(`{}`)))
		mux.ServeHTTP(httptest.NewRecorder(), req)
		st.mu.Lock()
		defer st.mu.Unlock()
		return append([]string(nil), st.askedTenants...)
	}

	// Bare-root route → shared "" tenant only (never the tenant-scoped pass).
	bare := post("/v1/_webhooks/foo")
	for _, tn := range bare {
		if tn != "" {
			t.Errorf("bare route queried tenant %q; want only the shared \"\" tenant; asked=%v", tn, bare)
		}
	}

	// Tenant-prefixed route → queries the URL tenant (then falls back to "").
	tenanted := post("/v1/_webhooks/jobember/foo")
	var sawJobember bool
	for _, tn := range tenanted {
		if tn == "jobember" {
			sawJobember = true
		}
	}
	if !sawJobember {
		t.Errorf("tenant-prefixed route never queried tenant %q; asked=%v", "jobember", tenanted)
	}
}

// busRunner publishes a terminal run-state event after OnRegistered so the
// ?sync path observes completion. It subscribes-side races are avoided
// because spawnSync subscribes BEFORE invoking RunOnce.
type busRunner struct {
	bus     *runstate.Bus
	runID   string
	agentID string
	// before are published ahead of the terminal event: what a run announces
	// while it is still running.
	before []runstate.RunStateEvent
}

func (r *busRunner) RunOnce(ctx context.Context, in runner.RunInput, cb runner.RunCallbacks) error {
	if cb.OnRegistered != nil {
		cb.OnRegistered(r.agentID, r.runID, "sess-1", "")
	}
	for _, evt := range r.before {
		evt.RunID, evt.AgentID, evt.UserID = r.runID, r.agentID, in.UserID
		r.bus.Publish(evt)
	}
	// Simulate the loop reaching a terminal state.
	r.bus.Publish(runstate.RunStateEvent{
		RunID:   r.runID,
		AgentID: r.agentID,
		UserID:  in.UserID,
		Status:  string(store.RunCompleted),
	})
	return nil
}

func TestReceiver_SyncMode_BlocksUntilTerminal_200(t *testing.T) {
	syncModeReturnsTerminal(t, nil)
}

// A run that waits — held for review, parked, blocked on a channel — announces
// the wait as a "running" transition. The sync response waits for the END of
// the run, so none of those may answer it.
func TestReceiver_SyncMode_HoldTransitionsDoNotAnswerEarly(t *testing.T) {
	syncModeReturnsTerminal(t, []runstate.RunStateEvent{
		{Status: string(store.RunRunning)},
		{Status: string(store.RunRunning), AwaitedState: "review", HoldExpiresAt: "2026-09-29T12:00:00Z"},
		{Status: string(store.RunRunning)},
		{Status: string(store.RunRunning), AwaitedState: "channel", AwaitedOn: "findings"},
	})
}

func syncModeReturnsTerminal(t *testing.T, before []runstate.RunStateEvent) {
	t.Helper()
	secret := "shhh"
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"goal":"g","user":"u-7"}`)
	wh := config.Webhook{Enabled: true, Delivery: "spawn", Agent: "x",
		Auth:         config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"},
		SyncResponse: config.WebhookSyncResponse{Enabled: true, TimeoutMs: 2000},
		PayloadMapping: map[string]string{
			"goal":    "$.goal",
			"user_id": "$.user",
		}}
	bus := runstate.NewBus()
	br := &busRunner{bus: bus, runID: "run-9", agentID: "agent-9", before: before}
	cfg := &config.Config{Webhooks: map[string]config.Webhook{"gh": wh}}
	rec := New(Deps{
		Cfg:          cfg,
		Runner:       br,
		RunStateBus:  bus,
		EnvAllowlist: map[string]bool{"WH_SECRET": true},
		Now:          fixedClock(now),
		Getenv:       mapGetenv(map[string]string{"WH_SECRET": secret}),
	})

	mux := http.NewServeMux()
	rec.Mount(mux)
	req := httptest.NewRequest(http.MethodPost, "/v1/_webhooks/gh?sync=true", bytesReader(body))
	req.Header.Set("X-Hub-Signature-256", githubSig(secret, body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var got map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got["status"] != "completed" || got["run_id"] != "run-9" {
		t.Errorf("body = %v, want status=completed run_id=run-9", got)
	}
}

func TestReceiver_SpawnSetupError_503(t *testing.T) {
	secret := "shhh"
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"goal":"a"}`)
	wh := config.Webhook{Enabled: true, Delivery: "spawn", Agent: "ghost",
		Auth: config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"}}
	fr := &fakeRunner{runErr: runner.ErrUnknownAgent}
	rec := newTestReceiver(t, map[string]config.Webhook{"gh": wh}, fr, nil, map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, now)

	h := http.Header{}
	h.Set("X-Hub-Signature-256", githubSig(secret, body))
	w := doPost(rec, "gh", body, h)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (unknown agent setup error)", w.Code)
	}
}

// undecodableVolume is a store whose volume row cannot be decoded.
type undecodableVolume struct{}

func (undecodableVolume) VolumeDefGetByName(context.Context, string, string) (store.VolumeDefRow, error) {
	return store.VolumeDefRow{Definition: []byte(`{}`)}, nil
}

// A sender retries a 5xx. A run refused because its volume could not be read
// is worth that; one refused by a corrupt volume row is not, and says so.
func TestReceiver_VolumeFaultsTellASenderWhetherToRetry(t *testing.T) {
	secret := "shhh"
	_, _, corrupt := lookup.VolumeDef(context.Background(), nil, undecodableVolume{}, "acme", "work")
	for _, tc := range []struct {
		err    error
		status int
		code   string
		logged string // an error for the second, which nobody resends
	}{
		{store.ErrVolumeUnavailable, http.StatusServiceUnavailable, "runtime_unavailable", `level=WARN msg="webhook: async run failed"`},
		{corrupt, http.StatusBadRequest, "volume_corrupt", `level=ERROR msg="webhook: run refused: a volume its agent binds is damaged"`},
	} {
		body := []byte(`{"goal":"a"}`)
		wh := config.Webhook{Enabled: true, Delivery: "spawn", Agent: "a",
			Auth: config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"}}
		rec := newTestReceiver(t, map[string]config.Webhook{"gh": wh}, &fakeRunner{runErr: tc.err}, nil,
			map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, time.Unix(1_700_000_000, 0))
		var logged bytes.Buffer
		rec.logger = slog.New(slog.NewTextHandler(&logged, nil))
		h := http.Header{}
		h.Set("X-Hub-Signature-256", githubSig(secret, body))
		w := doPost(rec, "gh", body, h)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.code) {
			t.Errorf("%v → %d %s, want %d %s", tc.err, w.Code, w.Body, tc.status, tc.code)
		}
		if !strings.Contains(logged.String(), tc.logged) {
			t.Errorf("%v logged %q, want %s", tc.err, logged.String(), tc.logged)
		}
	}
}

// fakeWebhookStore satisfies lookup.WebhookStore for the RFC H Decision
// 10 "Layer 2" durable-dedup tests. WebhookDefGetActive always misses (so
// the yaml cfg path resolves the Def); RunByIdempotencyKey returns a
// preconfigured run for a matching key.
type fakeWebhookStore struct {
	mu        sync.Mutex
	existing  map[string]store.Run // key -> run returned by RunByIdempotencyKey
	lookupErr error
	calls     int

	// on_complete hook recordings (WH-5b). channelPublishes + memorySets
	// capture the dispatched hooks so tests can assert they fired.
	channelPublishes []store.ChannelMessage
	memorySets       []memorySetCall

	// heldChannels marks runtime-declared `hold: true` channels for ChannelGet.
	heldChannels map[string]bool

	// askedTenants records every tenant passed to WebhookDefGetActive (RFC N).
	// Lets the URL-tenant route test assert the receiver threaded the
	// URL-derived tenant into the resolver.
	askedTenants []string

	// claimed holds the durable delivery keys, as webhook_deliveries does.
	claimed map[string]time.Time
}

type memorySetCall struct {
	scope   store.MemoryScope
	scopeID string
	key     string
	value   json.RawMessage
}

func (f *fakeWebhookStore) WebhookDefGetActive(_ context.Context, tenantID, name string) (store.WebhookDefRow, error) {
	f.mu.Lock()
	f.askedTenants = append(f.askedTenants, tenantID)
	f.mu.Unlock()
	return store.WebhookDefRow{}, &store.ErrNotFound{Kind: "webhook_def", ID: name}
}

func (f *fakeWebhookStore) RunByIdempotencyKey(_ context.Context, key string) (store.Run, bool, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.lookupErr != nil {
		return store.Run{}, false, f.lookupErr
	}
	r, ok := f.existing[key]
	return r, ok, nil
}

// RunByDeliveryKeys models both persisted columns with the one existing map.
func (f *fakeWebhookStore) RunByDeliveryKeys(ctx context.Context, keys []string) (store.Run, bool, error) {
	for _, k := range keys {
		if k == "" {
			continue
		}
		if r, ok, err := f.RunByIdempotencyKey(ctx, k); err != nil || ok {
			return r, ok, err
		}
	}
	return store.Run{}, false, nil
}

// WebhookDeliveryClaim models the store contract: all keys or none, a key
// held past now refuses the claim.
func (f *fakeWebhookStore) WebhookDeliveryClaim(_ context.Context, keys []string, now, expiresAt time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range keys {
		if exp, ok := f.claimed[k]; ok && exp.After(now) {
			return false, nil
		}
	}
	if f.claimed == nil {
		f.claimed = make(map[string]time.Time)
	}
	for _, k := range keys {
		f.claimed[k] = expiresAt
	}
	return true, nil
}

// WebhookDeliveryClaimRun takes no failed run's keys: a fake has no runs to
// read. The dedup_key tests use a real store.
func (f *fakeWebhookStore) WebhookDeliveryClaimRun(ctx context.Context, c store.WebhookRunClaim) (store.WebhookRunClaimResult, error) {
	ok, err := f.WebhookDeliveryClaim(ctx, c.Keys, c.Now, c.ExpiresAt)
	if !ok {
		return store.WebhookRunClaimResult{}, err
	}
	return store.WebhookRunClaimResult{Claimed: true, ClaimID: strings.Join(c.Keys, "\x00")}, err
}

func (f *fakeWebhookStore) WebhookDeliveryLinkRun(_ context.Context, _, _ string) (bool, error) {
	return true, nil
}

// WebhookDeliveryReleaseClaim releases the keys the fake's claim id names.
func (f *fakeWebhookStore) WebhookDeliveryReleaseClaim(ctx context.Context, claimID string) error {
	return f.WebhookDeliveryRelease(ctx, strings.Split(claimID, "\x00"))
}

func (f *fakeWebhookStore) RunReleaseFailedDeliveryKeys(_ context.Context, _ []string) error {
	return nil
}

func (f *fakeWebhookStore) WebhookDeliveryRelease(_ context.Context, keys []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range keys {
		delete(f.claimed, k)
	}
	return nil
}

func (f *fakeWebhookStore) ChannelPublish(_ context.Context, msg store.ChannelMessage, _ int) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channelPublishes = append(f.channelPublishes, msg)
	return "msg-1", 0, nil
}

// heldChannels names the RUNTIME-declared channels this fake reports as
// `hold: true`; anything else is not-found, the same answer a real store gives
// for a yaml-only or undeclared channel.
func (f *fakeWebhookStore) ChannelGet(_ context.Context, _, name string) (store.ChannelRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.heldChannels[name] {
		return store.ChannelRow{Name: name, Hold: true}, nil
	}
	return store.ChannelRow{}, &store.ErrNotFound{Kind: "channel", ID: name}
}

func (f *fakeWebhookStore) MemorySet(_ context.Context, _ string, scope store.MemoryScope, scopeID, key string, value json.RawMessage, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.memorySets = append(f.memorySets, memorySetCall{scope: scope, scopeID: scopeID, key: key, value: value})
	return nil
}

// snapshotHooks returns copies of the recorded hook calls under the lock, so
// a test reads a consistent view while the dispatch goroutine may still run.
func (f *fakeWebhookStore) snapshotHooks() ([]store.ChannelMessage, []memorySetCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]store.ChannelMessage(nil), f.channelPublishes...)
	ms := append([]memorySetCall(nil), f.memorySets...)
	return cp, ms
}

// newTestReceiverWithStore mirrors newTestReceiver but wires a store so
// the Layer-2 dedup path is exercised. A fixed DeliveryIDHeader lets the
// test control the delivery id (= idempotency key) deterministically.
func newTestReceiverWithStore(t *testing.T, webhooks map[string]config.Webhook, fr runner.Runner, st *fakeWebhookStore, env map[string]string, allow []string, now time.Time) *Receiver {
	t.Helper()
	cfg := &config.Config{Webhooks: webhooks}
	al := make(map[string]bool, len(allow))
	for _, n := range allow {
		al[n] = true
	}
	rec := New(Deps{
		Cfg:          cfg,
		Store:        st,
		Runner:       fr,
		EnvAllowlist: al,
		Now:          fixedClock(now),
		Getenv:       mapGetenv(env),
	})
	// The channel writer main.go wires, resolving a channel's hold the way the
	// server does: yaml first (read at write time — tests set it after New),
	// then the tenant's runtime row.
	rec.publisher = &channels.StorePublisher{
		Store: channelWriteShim{f: st},
		Defs: func(ctx context.Context, tenantID, channel string) (channels.WriteDef, error) {
			if def, ok := rec.cfg.Channels[channel]; ok {
				return channels.WriteDef{Hold: def.Hold}, nil
			}
			row, err := st.ChannelGet(ctx, tenantID, channel)
			if err != nil {
				return channels.WriteDef{}, nil
			}
			return channels.WriteDef{Hold: row.Hold}, nil
		},
	}
	return rec
}

// channelWriteShim lets the channel writer record into the fake store: the
// writer calls only ChannelPublish.
type channelWriteShim struct {
	store.Store
	f *fakeWebhookStore
}

func (s channelWriteShim) ChannelPublish(ctx context.Context, msg store.ChannelMessage, max int) (string, int, error) {
	return s.f.ChannelPublish(ctx, msg, max)
}

// TestReceiver_Layer2Dedup_ExistingRunReturnedWithoutSpawn pins the RFC H
// Decision 10 BEFORE-spawn check: a delivery whose id already has a run
// (e.g. a redelivery past the in-memory Layer-1 TTL) returns the existing
// run id as 202 WITHOUT invoking the runner.
func TestReceiver_Layer2Dedup_ExistingRunReturnedWithoutSpawn(t *testing.T) {
	secret := "shhh"
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"goal":"do it"}`)
	const did = "delivery-abc"

	wh := config.Webhook{
		Enabled:  true,
		Delivery: "spawn",
		Agent:    "researcher",
		Auth: config.WebhookAuth{
			Kind: "hmac", Header: "X-Hub-Signature-256",
			SigningSecretEnv: "WH_SECRET", DeliveryIDHeader: "X-Delivery-Id",
		},
		PayloadMapping: map[string]string{"goal": "$.goal"},
	}
	fr := &fakeRunner{runID: "run-fresh", agentID: "agent-fresh"}
	st := &fakeWebhookStore{existing: map[string]store.Run{staticDedupKey("gh", did): {ID: "run-existing", AgentID: "agent-existing"}}}
	rec := newTestReceiverWithStore(t, map[string]config.Webhook{"gh": wh}, fr, st, map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, now)

	h := http.Header{}
	h.Set("X-Hub-Signature-256", githubSig(secret, body))
	h.Set("X-Delivery-Id", did)
	w := doPost(rec, "gh", body, h)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if fr.called {
		t.Error("runner WAS invoked; Layer-2 dedup should have short-circuited the spawn")
	}
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["run_id"] != "run-existing" {
		t.Errorf("run_id = %q, want run-existing (the deduped run)", got["run_id"])
	}
	if got["deduped"] != "true" {
		t.Errorf("deduped = %q, want true", got["deduped"])
	}
	// A re-send, and counted as one — not as a second accepted delivery.
	if v := newestVerdict(t, rec, "gh"); v != verdictAcceptedReplay {
		t.Errorf("recorded verdict = %q, want %q", v, verdictAcceptedReplay)
	}
}

// TestReceiver_Layer2Dedup_ConcurrentRaceResolvesToWinner pins the
// concurrent-race path: the BEFORE-spawn check misses (no run yet), but a
// racing request won the CreateRun insert, so this request's RunOnce
// returns ErrDuplicateIdempotencyKey. The receiver re-looks-up the winner
// and returns it as 202 — NOT a 503.
func TestReceiver_Layer2Dedup_ConcurrentRaceResolvesToWinner(t *testing.T) {
	secret := "shhh"
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"goal":"do it"}`)
	const did = "delivery-race"

	wh := config.Webhook{
		Enabled:  true,
		Delivery: "spawn",
		Agent:    "researcher",
		Auth: config.WebhookAuth{
			Kind: "hmac", Header: "X-Hub-Signature-256",
			SigningSecretEnv: "WH_SECRET", DeliveryIDHeader: "X-Delivery-Id",
		},
		PayloadMapping: map[string]string{"goal": "$.goal"},
	}
	// fakeRunner returns the dup sentinel BEFORE OnRegistered (setup-time),
	// modelling the loser of the insert race.
	fr := &fakeRunner{runErr: store.ErrDuplicateIdempotencyKey}
	// The store's BEFORE-spawn lookup misses first, then HITS on the
	// re-lookup after the dup error. Pre-seed the winner so the re-lookup
	// resolves it. (The BEFORE-check and the re-lookup both call the same
	// fake; pre-seeding means the BEFORE-check would also hit — so instead
	// we leave existing empty and flip it via a tiny indirection.)
	// The winner persisted the body key: a GitHub signature covers the body
	// only, so the body hash, not the unsigned delivery id, is the run's key.
	st := &raceStore{winner: store.Run{ID: "run-winner", AgentID: "agent-winner"}, key: staticDedupKey("gh", bodyHashID(body))}
	rec := New(Deps{
		Cfg:          &config.Config{Webhooks: map[string]config.Webhook{"gh": wh}},
		Store:        st,
		Runner:       fr,
		EnvAllowlist: map[string]bool{"WH_SECRET": true},
		Now:          fixedClock(now),
		Getenv:       mapGetenv(map[string]string{"WH_SECRET": secret}),
	})

	h := http.Header{}
	h.Set("X-Hub-Signature-256", githubSig(secret, body))
	h.Set("X-Delivery-Id", did)
	w := doPost(rec, "gh", body, h)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (race resolved to winner); body=%s", w.Code, w.Body.String())
	}
	if !fr.called {
		t.Error("runner should have been invoked (this is the insert-race loser path)")
	}
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["run_id"] != "run-winner" {
		t.Errorf("run_id = %q, want run-winner (re-lookup after dup)", got["run_id"])
	}
	if got["deduped"] != "true" {
		t.Errorf("deduped = %q, want true", got["deduped"])
	}
	// The racing request ran it: this one is a re-send, counted as one.
	if v := newestVerdict(t, rec, "gh"); v != verdictAcceptedReplay {
		t.Errorf("recorded verdict = %q, want %q", v, verdictAcceptedReplay)
	}
}

// raceStore models the insert-race timeline: the FIRST RunByIdempotencyKey
// (the BEFORE-spawn check) misses; subsequent calls (the post-dup
// re-lookup) hit the winner. This reproduces the window where two requests
// both pass the BEFORE-check and only one wins the unique-index insert.
type raceStore struct {
	winner store.Run
	key    string
	calls  int
}

func (s *raceStore) WebhookDefGetActive(_ context.Context, _, name string) (store.WebhookDefRow, error) {
	return store.WebhookDefRow{}, &store.ErrNotFound{Kind: "webhook_def", ID: name}
}

func (s *raceStore) RunByIdempotencyKey(_ context.Context, key string) (store.Run, bool, error) {
	s.calls++
	if s.calls == 1 {
		return store.Run{}, false, nil // BEFORE-spawn check: no run yet
	}
	if key == s.key {
		return s.winner, true, nil // re-lookup after the dup error
	}
	return store.Run{}, false, nil
}

// RunByDeliveryKeys shares the call count, so the BEFORE-spawn check (now
// this lookup) is still the one that misses.
func (s *raceStore) RunByDeliveryKeys(_ context.Context, keys []string) (store.Run, bool, error) {
	s.calls++
	if s.calls == 1 {
		return store.Run{}, false, nil
	}
	for _, k := range keys {
		if k != "" && k == s.key {
			return s.winner, true, nil
		}
	}
	return store.Run{}, false, nil
}

// The race tests deliver by spawn, which claims nothing.
func (s *raceStore) WebhookDeliveryClaim(_ context.Context, _ []string, _, _ time.Time) (bool, error) {
	return true, nil
}

func (s *raceStore) WebhookDeliveryRelease(_ context.Context, _ []string) error {
	return nil
}

func (s *raceStore) WebhookDeliveryClaimRun(_ context.Context, _ store.WebhookRunClaim) (store.WebhookRunClaimResult, error) {
	return store.WebhookRunClaimResult{Claimed: true, ClaimID: "c"}, nil
}

func (s *raceStore) WebhookDeliveryLinkRun(_ context.Context, _, _ string) (bool, error) {
	return true, nil
}

func (s *raceStore) WebhookDeliveryReleaseClaim(_ context.Context, _ string) error {
	return nil
}

func (s *raceStore) RunReleaseFailedDeliveryKeys(_ context.Context, _ []string) error {
	return nil
}

// ChannelPublish + MemorySet satisfy lookup.WebhookStore (WH-5b). The race
// tests never declare on_complete hooks, so no-ops suffice.
func (s *raceStore) ChannelGet(_ context.Context, _, name string) (store.ChannelRow, error) {
	return store.ChannelRow{}, &store.ErrNotFound{Kind: "channel", ID: name}
}

func (s *raceStore) ChannelPublish(_ context.Context, _ store.ChannelMessage, _ int) (string, int, error) {
	return "", 0, nil
}

func (s *raceStore) MemorySet(_ context.Context, _ string, _ store.MemoryScope, _, _ string, _ json.RawMessage, _ time.Duration) error {
	return nil
}
