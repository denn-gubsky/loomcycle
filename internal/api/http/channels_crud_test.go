package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// channelCRUDFixture builds a Server wired against an in-memory sqlite
// store + a non-system "team-updates" channel (scope=global) + a per-user
// "inbox" channel (scope=user). Covers both the admin and per-user
// URL families.
func channelCRUDFixture(t *testing.T) (*Server, store.Store, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	cfg := &config.Config{
		Channels: map[string]config.Channel{
			"team-updates": {Scope: "global", Semantic: "broadcast", MaxMessages: 100},
			"inbox":        {Scope: "user", Semantic: "broadcast", MaxMessages: 100},
		},
		Env: config.Env{
			// Authed requests below run as the legacy LOOMCYCLE_AUTH_TOKEN
			// principal, whose tenant is "default" (auth_principal.go). RFC N:
			// the wire publish path stamps that tenant, so direct-store
			// readbacks in these tests read under tenant "default".
			AuthToken:             "test-token",
			ChannelsLongPollCapMS: 1000,
		},
	}
	hookReg := hooks.NewSet()
	bus := channels.NewBus()
	sched := channels.NewScheduler(bus, 100)
	srv := &Server{
		cfgHolder:      config.NewHolder(cfg),
		store:          s,
		cancelReg:      cancel.NewRegistry(),
		sessionLocks:   runner.NewSessionLockMap(),
		hookDispatcher: hooks.NewDispatcher(hookReg, nil),
		sem:            concurrency.New(8, 16, 30000),
	}
	srv.SetSystemPublisher(&channels.StorePublisher{Store: s, Bus: bus, Scheduler: sched})
	srv.SetChannelBus(bus)
	return srv, s, func() { _ = s.Close() }
}

// TestChannelPurge_AllowedOnYamlChannel is the F20 follow-up: purge clears a
// yaml-declared channel's buffered messages WITHOUT touching its definition —
// the op that previously needed a raw channel_messages delete. Contrast with
// DELETE, which refuses the same channel (yaml is immutable). Exercises the
// full REST → Connector.PurgeChannel → store.ChannelPurge path.
func TestChannelPurge_AllowedOnYamlChannel(t *testing.T) {
	srv, s, cleanup := channelCRUDFixture(t)
	defer cleanup()

	// Buffer two messages on the yaml-declared "team-updates" channel.
	for _, ev := range []string{"a", "b"} {
		body := `{"payload":{"event":"` + ev + `"}}`
		req := authedRequest("POST", "/v1/_channels/team-updates/publish", strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.Mux().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("publish %s: status %d (%s)", ev, rec.Code, rec.Body.String())
		}
	}

	// Sanity: DELETE refuses a yaml channel (409) — purge must succeed
	// where delete cannot, which is the entire point of the op.
	delReq := authedRequest("DELETE", "/v1/_channels/team-updates", nil)
	delRec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusConflict {
		t.Fatalf("DELETE yaml channel: status %d, want 409", delRec.Code)
	}

	// PURGE clears the buffered messages.
	purgeReq := authedRequest("POST", "/v1/_channels/team-updates/purge", nil)
	purgeRec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(purgeRec, purgeReq)
	if purgeRec.Code != http.StatusOK {
		t.Fatalf("purge: status %d (%s)", purgeRec.Code, purgeRec.Body.String())
	}
	var res connector.ChannelPurgeResult
	if err := json.NewDecoder(purgeRec.Body).Decode(&res); err != nil {
		t.Fatalf("decode purge result: %v", err)
	}
	if res.Name != "team-updates" || res.Purged != 2 {
		t.Errorf("purge result = %+v, want {team-updates 2}", res)
	}

	// The channel is now empty but still declared (peek works, returns 0).
	rows, err := s.ChannelPeek(t.Context(), "default", "team-updates", store.MemoryScopeGlobal, "", "", 10)
	if err != nil {
		t.Fatalf("ChannelPeek after purge: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("after purge: %d messages remain, want 0", len(rows))
	}
}

// TestChannelPurge_NotFound 404s on a name that is neither yaml-declared nor
// in the runtime substrate.
func TestChannelPurge_NotFound(t *testing.T) {
	srv, _, cleanup := channelCRUDFixture(t)
	defer cleanup()

	req := authedRequest("POST", "/v1/_channels/ghost/purge", nil)
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("purge unknown channel: status %d, want 404 (body %s)", rec.Code, rec.Body.String())
	}
}

// TestAdminChannelPublish_HappyPath verifies a bearer-authed POST to
// the admin publish endpoint stores the message + returns the
// expected wire shape.
func TestAdminChannelPublish_HappyPath(t *testing.T) {
	srv, s, cleanup := channelCRUDFixture(t)
	defer cleanup()

	body := `{"payload":{"event":"hello","ts":"2026-05-22T12:00:00Z"}}`
	req := authedRequest("POST", "/v1/_channels/team-updates/publish", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp connector.ChannelPublishResult
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.HasPrefix(resp.MsgID, "msg_") {
		t.Errorf("MsgID = %q, want msg_ prefix", resp.MsgID)
	}
	if resp.Channel != "team-updates" {
		t.Errorf("Channel = %q, want team-updates", resp.Channel)
	}

	// Verify the row landed at scope=global, scope_id="".
	rows, err := s.ChannelPeek(t.Context(), "default", "team-updates", store.MemoryScopeGlobal, "", "", 10)
	if err != nil {
		t.Fatalf("ChannelPeek: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != resp.MsgID {
		t.Errorf("store rows = %+v, want one matching msg_id", rows)
	}
}

// TestAdminChannelPublish_RefusesUndeclared ensures channels not in
// `cfg.Channels` are rejected at the HTTP boundary with 404 (same
// posture as the in-band tool's resolveChannel).
func TestAdminChannelPublish_RefusesUndeclared(t *testing.T) {
	srv, _, cleanup := channelCRUDFixture(t)
	defer cleanup()

	body := `{"payload":{}}`
	req := authedRequest("POST", "/v1/_channels/not-declared/publish", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 (channel_not_declared); body=%s", rec.Code, rec.Body.String())
	}
}

// TestAdminChannelPublish_AllowedOnRuntimeChannel is the F29 regression for
// the admin publish route: POST /v1/_channels/{name}/publish must succeed on a
// channel declared at runtime (POST /v1/_channels, persisted in the channels
// table). Before the fix requireChannelDeclared read cfg.Channels (yaml) only,
// so a runtime channel 404'd `channel_not_declared`.
func TestAdminChannelPublish_AllowedOnRuntimeChannel(t *testing.T) {
	srv, s, cleanup := channelCRUDFixture(t)
	defer cleanup()

	// Create under tenant "default" — the tenant the authed publish resolves
	// under (legacy LOOMCYCLE_AUTH_TOKEN principal), so requireChannelDeclared
	// finds it (RFC N).
	if err := s.ChannelsCreate(t.Context(), store.ChannelRow{
		Name: "runtime-ch", TenantID: "default", Scope: "global", Semantic: "broadcast", MaxMessages: 50,
	}); err != nil {
		t.Fatalf("ChannelsCreate: %v", err)
	}

	body := `{"payload":{"event":"hi"}}`
	req := authedRequest("POST", "/v1/_channels/runtime-ch/publish", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("publish to runtime channel: status %d, want 200 (F29); body=%s", rec.Code, rec.Body.String())
	}

	rows, err := s.ChannelPeek(t.Context(), "default", "runtime-ch", store.MemoryScopeGlobal, "", "", 10)
	if err != nil {
		t.Fatalf("ChannelPeek: %v", err)
	}
	if len(rows) != 1 {
		t.Errorf("after publish: %d messages, want 1", len(rows))
	}
}

// TestChannelPolicy_IncludesRuntimeChannel is the F29 regression for the
// in-agent Channel tool: a runtime-declared channel must appear in the per-run
// channel policy (channelPolicyForAgent) so the tool can pub/sub to it. Before
// the fix the policy map was built from cfg.Channels (yaml) only, so the tool
// refused the channel with "not declared in operator config".
func TestChannelPolicy_IncludesRuntimeChannel(t *testing.T) {
	srv, s, cleanup := channelCRUDFixture(t)
	defer cleanup()

	if err := s.ChannelsCreate(t.Context(), store.ChannelRow{
		Name: "runtime-ch", Scope: "global", Semantic: "broadcast", MaxMessages: 50,
	}); err != nil {
		t.Fatalf("ChannelsCreate: %v", err)
	}

	agentDef := config.AgentDef{
		Channels: config.AgentChannelACL{Subscribe: []string{"runtime-ch"}},
	}
	pol := srv.channelPolicyForAgent(t.Context(), agentDef)
	def, ok := pol.Channels["runtime-ch"]
	if !ok {
		t.Fatalf("runtime channel absent from policy map (F29); map=%v", pol.Channels)
	}
	if def.Scope != "global" || def.MaxMessages != 50 {
		t.Errorf("policy def = %+v, want scope=global max_messages=50", def)
	}
	// yaml channels stay present (precedence + refusal phrasing).
	if _, ok := pol.Channels["team-updates"]; !ok {
		t.Errorf("yaml channel team-updates dropped from policy map")
	}
}

// TestAdminChannelPublish_RequiresBearer guards the auth middleware
// wiring on the new route.
func TestAdminChannelPublish_RequiresBearer(t *testing.T) {
	srv, _, cleanup := channelCRUDFixture(t)
	defer cleanup()

	req := httptest.NewRequest("POST", "/v1/_channels/team-updates/publish", strings.NewReader(`{"payload":{}}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}

// TestAdminChannelSubscribe_HappyPath publishes then subscribes; the
// batch comes back with the published message + a next_cursor that
// matches the auto-commit advance.
func TestAdminChannelSubscribe_HappyPath(t *testing.T) {
	srv, _, cleanup := channelCRUDFixture(t)
	defer cleanup()

	// Publish via the HTTP path so the bus.Notify wire is exercised.
	pubBody := `{"payload":{"event":"first"}}`
	pubReq := authedRequest("POST", "/v1/_channels/team-updates/publish", strings.NewReader(pubBody))
	pubRec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(pubRec, pubReq)
	if pubRec.Code != http.StatusOK {
		t.Fatalf("publish prereq failed: %d %s", pubRec.Code, pubRec.Body.String())
	}

	// Subscribe — no wait_ms, so this is a one-shot read.
	subReq := authedRequest("POST", "/v1/_channels/team-updates/subscribe", strings.NewReader(`{}`))
	subRec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(subRec, subReq)

	if subRec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", subRec.Code, subRec.Body.String())
	}
	var resp connector.ChannelSubscribeResult
	if err := json.NewDecoder(subRec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Messages) != 1 {
		t.Fatalf("Messages count = %d, want 1; resp=%+v", len(resp.Messages), resp)
	}
	if resp.NextCursor == "" {
		t.Error("NextCursor empty — expected auto-commit advance")
	}
	if !strings.Contains(string(resp.Messages[0].Value), "first") {
		t.Errorf("Messages[0].Value = %s", string(resp.Messages[0].Value))
	}
}

// TestAdminChannelPeek_DoesNotAdvanceCursor ensures peek is non-
// destructive: a subsequent subscribe still returns the same message.
func TestAdminChannelPeek_DoesNotAdvanceCursor(t *testing.T) {
	srv, _, cleanup := channelCRUDFixture(t)
	defer cleanup()

	// Seed one message.
	pubReq := authedRequest("POST", "/v1/_channels/team-updates/publish", strings.NewReader(`{"payload":{"k":"v"}}`))
	pubRec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(pubRec, pubReq)

	// Peek twice — both should return the message.
	for i := 0; i < 2; i++ {
		req := authedRequest("GET", "/v1/_channels/team-updates/peek?max_messages=5", nil)
		rec := httptest.NewRecorder()
		srv.Mux().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("peek %d: status = %d, body=%s", i, rec.Code, rec.Body.String())
		}
		var resp connector.ChannelPeekResult
		_ = json.NewDecoder(rec.Body).Decode(&resp)
		if len(resp.Messages) != 1 {
			t.Errorf("peek %d: got %d messages, want 1", i, len(resp.Messages))
		}
	}
}

// TestUserChannelPublish_ScopesByPath verifies the per-user route
// stores a message at scope=user with scope_id derived from the URL
// path — not from any body field a caller could forge.
func TestUserChannelPublish_ScopesByPath(t *testing.T) {
	srv, s, cleanup := channelCRUDFixture(t)
	defer cleanup()

	body := `{"payload":{"to":"alice","subject":"hi"}}`
	req := authedRequest("POST", "/v1/users/alice/channels/inbox/publish", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}

	// Check scope=user, scope_id="alice".
	rows, err := s.ChannelPeek(t.Context(), "default", "inbox", store.MemoryScopeUser, "alice", "", 10)
	if err != nil {
		t.Fatalf("ChannelPeek scope=user alice: %v", err)
	}
	if len(rows) != 1 {
		t.Errorf("scope=user alice rows = %d, want 1", len(rows))
	}

	// And the global scope row should NOT have this message.
	rowsG, _ := s.ChannelPeek(t.Context(), "default", "inbox", store.MemoryScopeGlobal, "", "", 10)
	if len(rowsG) != 0 {
		t.Errorf("scope=global rows = %d, want 0 (per-user routes must scope by URL path)", len(rowsG))
	}
}

// TestUserChannelPublish_RefusesInvalidUserID guards the user_id
// regex check we apply at handler entry.
func TestUserChannelPublish_RefusesInvalidUserID(t *testing.T) {
	srv, _, cleanup := channelCRUDFixture(t)
	defer cleanup()

	// A space is outside the user-id rule ("alice@bob" is a valid gate-style id).
	req := authedRequest("POST", "/v1/users/alice%20bob/channels/inbox/publish", strings.NewReader(`{"payload":{}}`))
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 (invalid_user_id)", rec.Code)
	}
}

// TestAdminChannelAck_CursorRegression maps the typed store error to
// HTTP 409 — the wire contract for monotonic-cursor violations. Uses
// an explicit older cursor (encoded at unix epoch) because cur_0 /
// empty cursor are treated as "no-op" by the store, not regression.
func TestAdminChannelAck_CursorRegression(t *testing.T) {
	srv, _, cleanup := channelCRUDFixture(t)
	defer cleanup()

	// Publish + subscribe (auto-commits) to advance the cursor.
	pubReq := authedRequest("POST", "/v1/_channels/team-updates/publish", strings.NewReader(`{"payload":{"x":1}}`))
	srv.Mux().ServeHTTP(httptest.NewRecorder(), pubReq)
	subReq := authedRequest("POST", "/v1/_channels/team-updates/subscribe", strings.NewReader(`{}`))
	subRec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(subRec, subReq)

	// Build a cursor at unix epoch — guaranteed older than the
	// just-committed one (which encodes "now-ish").
	older := store.EncodeChannelCursor(time.Unix(0, 0), "msg_000000000000000000000000")
	ackBody := `{"cursor":"` + older + `"}`
	ackReq := authedRequest("POST", "/v1/_channels/team-updates/ack", strings.NewReader(ackBody))
	ackRec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(ackRec, ackReq)

	if ackRec.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409 (channel_cursor_regression); body=%s", ackRec.Code, ackRec.Body.String())
	}
}

// TestAdminChannelSubscribe_ZeroWaitMSReturnsImmediately confirms that
// wait_ms=0 (the poll-and-return shape) does NOT block waiting for new
// messages. Without this guard, a future regression that always called
// Bus.Wait could hang n8n workers indefinitely on empty channels.
func TestAdminChannelSubscribe_ZeroWaitMSReturnsImmediately(t *testing.T) {
	srv, _, cleanup := channelCRUDFixture(t)
	defer cleanup()

	start := time.Now()
	req := authedRequest("POST", "/v1/_channels/team-updates/subscribe", strings.NewReader(`{"wait_ms":0}`))
	rec := httptest.NewRecorder()
	srv.Mux().ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	// Empty channel + wait_ms=0 → must return well under the
	// ChannelsLongPollCapMS (1000ms in this fixture). A real return
	// is sub-millisecond; we give 250ms of headroom for slow CI.
	if elapsed > 250*time.Millisecond {
		t.Errorf("wait_ms=0 on empty channel took %v — should return immediately", elapsed)
	}
	var resp connector.ChannelSubscribeResult
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.Messages) != 0 {
		t.Errorf("Messages = %d, want 0 (empty channel)", len(resp.Messages))
	}
}

// TestAdminChannelSubscribe_LongPollCappedToOperatorLimit pins that a
// caller-requested wait_ms exceeding the operator's configured
// ChannelsLongPollCapMS is clamped to the cap. Fixture sets the cap
// to 1000ms; we request 999999ms (~16 minutes) and assert the call
// returns within ~1500ms (the cap plus generous slack).
func TestAdminChannelSubscribe_LongPollCappedToOperatorLimit(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		srv, _, cleanup := channelCRUDFixture(t)
		defer cleanup()

		start := time.Now()
		req := authedRequest("POST", "/v1/_channels/team-updates/subscribe", strings.NewReader(`{"wait_ms":999999}`))
		rec := httptest.NewRecorder()
		srv.Mux().ServeHTTP(rec, req)
		elapsed := time.Since(start)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		// The fixture's ChannelsLongPollCapMS = 1000ms. With 1500ms of
		// slack the test stays robust on slow CI while failing loudly if
		// the cap is bypassed (a regression would block for ~999s).
		if elapsed > 1500*time.Millisecond {
			t.Errorf("subscribe wait_ms=999999 took %v — operator cap (1000ms) not enforced", elapsed)
		}
		var resp connector.ChannelSubscribeResult
		_ = json.NewDecoder(rec.Body).Decode(&resp)
		if len(resp.Messages) != 0 {
			t.Errorf("Messages = %d on empty channel, want 0", len(resp.Messages))
		}
	})
}

// RFC HL: a run's channel policy carries its agent's listen list, and an agent
// whose only channel grant is listen still sees the runtime channels.
func TestChannelPolicy_CarriesListen(t *testing.T) {
	srv, s, cleanup := channelCRUDFixture(t)
	defer cleanup()
	if err := s.ChannelsCreate(t.Context(), store.ChannelRow{Name: "app/events", Scope: "user", Semantic: "queue"}); err != nil {
		t.Fatalf("ChannelsCreate: %v", err)
	}
	pol := srv.channelPolicyForAgent(t.Context(), config.AgentDef{Channels: config.AgentChannelACL{Listen: []string{"app/events"}}})
	if all, l := pol.GrantsFor("listen"); all || len(l) != 1 || l[0] != "app/events" {
		t.Errorf("GrantsFor(listen) = %v %v, want false [app/events]", all, l)
	}
	if _, ok := pol.Channels["app/events"]; !ok {
		t.Errorf("a listen-only agent's policy lacks the runtime channel; map=%v", pol.Channels)
	}
}
