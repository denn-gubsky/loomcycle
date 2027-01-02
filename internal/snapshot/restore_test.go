package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/snapshot/migrations"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestRoundTrip_SameInstance_EmptyStore — capture empty store, restore
// into a fresh store, capture again. The two captures must be
// structurally equivalent (created_at differs by design; everything
// else equal).
func TestRoundTrip_SameInstance_EmptyStore(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()

	// Capture from src.
	_, raw, err := Capture(context.Background(), src, CaptureOptions{})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	// Restore into dst.
	result, err := Restore(context.Background(), dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if result.PausedRunsRestored != 0 {
		t.Errorf("PausedRunsRestored = %d, want 0 (empty source)", result.PausedRunsRestored)
	}
	if result.MemoryRestored != 0 {
		t.Errorf("MemoryRestored = %d, want 0", result.MemoryRestored)
	}

	// Re-capture from dst.
	_, raw2, err := Capture(context.Background(), dst, CaptureOptions{})
	if err != nil {
		t.Fatalf("re-Capture: %v", err)
	}

	// Compare envelope sections (ignoring created_at).
	if err := assertEnvelopesStructurallyEqual(raw, raw2); err != nil {
		t.Error(err)
	}
}

// TestRoundTrip_WithMemoryAndAgentDefs — populate the source store
// with memory rows + agent defs, capture, restore, verify the dest
// has the same row count + contents.
func TestRoundTrip_WithMemoryAndAgentDefs(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()

	ctx := context.Background()

	// Seed src.
	for i, key := range []string{"a", "b", "c"} {
		if err := src.MemorySet(ctx, "", store.MemoryScope("agent"), "agentX", key, []byte(`"v`+string(rune('0'+i))+`"`), 0); err != nil {
			t.Fatal(err)
		}
	}
	def, err := src.AgentDefCreate(ctx, store.AgentDefRow{
		DefID:                  "def_test_1",
		Name:                   "test-agent",
		Version:                1,
		Definition:             json.RawMessage(`{"system":"you are a test"}`),
		CreatedAt:              mustParseTime(t, "2026-05-01T00:00:00Z"),
		BootstrappedFromStatic: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = def

	// Capture + restore.
	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	result, err := Restore(ctx, dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.MemoryRestored != 3 {
		t.Errorf("MemoryRestored = %d, want 3", result.MemoryRestored)
	}
	if result.AgentDefsRestored != 1 {
		t.Errorf("AgentDefsRestored = %d, want 1", result.AgentDefsRestored)
	}

	// Verify dst has the rows.
	mem, err := dst.SnapshotReadMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(mem) != 3 {
		t.Errorf("dst memory = %d, want 3", len(mem))
	}
	defs, err := dst.SnapshotReadAgentDefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 1 || defs[0].DefID != "def_test_1" {
		t.Errorf("dst agent_defs = %+v", defs)
	}
}

// TestSnapshot_TenantRoundTrip pins RFC BL: capture→restore preserves each
// base-memory row's tenant partition — two tenants sharing the SAME
// scope/scope_id/key keep distinct values — and a legacy "" row (whose entry
// carries no tenant_id, since it's omitempty) restores into the "" tenant.
// Fails on the pre-turn-on code, whose memory-section DTO dropped tenant_id, so
// the two rows collapsed onto "" and one clobbered the other (INSERT OR IGNORE).
func TestSnapshot_TenantRoundTrip(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	// Same (scope, scope_id, key) under two tenants with distinct values, plus a
	// legacy row under the "" tenant (its captured entry omits tenant_id).
	if err := src.MemorySet(ctx, "A", store.MemoryScopeUser, "u1", "voice", []byte(`"from-a"`), 0); err != nil {
		t.Fatal(err)
	}
	if err := src.MemorySet(ctx, "B", store.MemoryScopeUser, "u1", "voice", []byte(`"from-b"`), 0); err != nil {
		t.Fatal(err)
	}
	if err := src.MemorySet(ctx, "", store.MemoryScopeUser, "u1", "legacy", []byte(`"old"`), 0); err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Capture stamps the real tenant into the envelope (the "" row omits it).
	if !strings.Contains(string(raw), `"tenant_id":"A"`) || !strings.Contains(string(raw), `"tenant_id":"B"`) {
		t.Errorf("captured snapshot missing per-tenant memory entries: %s", raw)
	}

	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}

	// Each tenant's row round-trips into its own partition with its own value.
	if got, err := dst.MemoryGet(ctx, "A", store.MemoryScopeUser, "u1", "voice"); err != nil || string(got.Value) != `"from-a"` {
		t.Errorf("tenant A restored = %q err=%v, want \"from-a\"", got.Value, err)
	}
	if got, err := dst.MemoryGet(ctx, "B", store.MemoryScopeUser, "u1", "voice"); err != nil || string(got.Value) != `"from-b"` {
		t.Errorf("tenant B restored = %q err=%v, want \"from-b\"", got.Value, err)
	}
	// The legacy tenant-less entry restores under "" (graceful cross-version).
	if got, err := dst.MemoryGet(ctx, "", store.MemoryScopeUser, "u1", "legacy"); err != nil || string(got.Value) != `"old"` {
		t.Errorf("legacy \"\" row = %q err=%v, want \"old\"", got.Value, err)
	}
}

// TestRoundTrip_PreservesDefTenantID pins the RFC AP review #2 fix: a snapshot
// capture→restore must PRESERVE each def's owning tenant. Before the fix the
// snapshot DTO types dropped tenant_id, so every def (Agent/Skill/Team/MCPServer)
// collapsed to the shared "" tenant on restore — a cross-tenant disclosure +
// same-name active-pointer collisions. This seeds each family under a DISTINCT
// tenant and asserts the tenant round-trips, including the active pointer.
func TestRoundTrip_PreservesDefTenantID(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	def := json.RawMessage(`{"x":1}`)
	if _, err := src.AgentDefCreate(ctx, store.AgentDefRow{DefID: "ad1", Name: "a", Version: 1, TenantID: "acme", Definition: def}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.SkillDefCreate(ctx, store.SkillDefRow{DefID: "sd1", Name: "s", Version: 1, TenantID: "beta", Definition: def}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.TeamDefCreate(ctx, store.TeamDefRow{DefID: "td1", Name: "t", Version: 1, TenantID: "gamma", Definition: def}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.MCPServerDefCreate(ctx, store.MCPServerDefRow{DefID: "md1", Name: "m", Version: 1, TenantID: "delta", Definition: def}); err != nil {
		t.Fatal(err)
	}
	// An active pointer in a non-empty tenant — the active section must carry it too.
	if err := src.AgentDefSetActive(ctx, "acme", "a", "ad1", "agentX", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}

	tenantOf := func(kind string) string {
		switch kind {
		case "agent":
			d, _ := dst.SnapshotReadAgentDefs(ctx)
			return d[0].TenantID
		case "skill":
			d, _ := dst.SnapshotReadSkillDefs(ctx)
			return d[0].TenantID
		case "team":
			d, _ := dst.SnapshotReadTeamDefs(ctx)
			return d[0].TenantID
		case "mcp":
			d, _ := dst.SnapshotReadMCPServerDefs(ctx)
			return d[0].TenantID
		}
		return ""
	}
	for _, tc := range []struct{ kind, want string }{
		{"agent", "acme"}, {"skill", "beta"}, {"team", "gamma"}, {"mcp", "delta"},
	} {
		if got := tenantOf(tc.kind); got != tc.want {
			t.Errorf("%s def restored under tenant %q, want %q (tenant dropped)", tc.kind, got, tc.want)
		}
	}
	// The active pointer's tenant must survive too.
	act, err := dst.SnapshotReadAgentDefActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(act) != 1 || act[0].TenantID != "acme" {
		t.Errorf("agent_def_active restored = %+v, want tenant acme", act)
	}
}

// TestRoundTrip_PreservesAgentDefSampling pins the v0.28.0 contract that a
// substrate-authored agent's per-agent LLM sampling block (temperature, top_p,
// seed, stop — the breeder/exp6 path) survives capture → Export (the external
// snapshot file) → Restore. Snapshot captures the agent_defs Definition as an
// opaque JSON blob, so sampling rides along for free — but this locks the
// invariant so a future change that re-serialises or normalises the definition
// can't silently drop it. Specifically guards the temperature: 0.0 edge:
// 0.0 is DETERMINISTIC, distinct from "unset" (nil → provider default), so a
// lossy round-trip that collapses the zero would be a real bug.
func TestRoundTrip_PreservesAgentDefSampling(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	zero, topP := 0.0, 0.95
	seed := 7
	samp := &config.Sampling{
		Temperature: &zero, // deterministic — the load-bearing edge
		TopP:        &topP,
		Seed:        &seed,
		Stop:        []string{"END"},
	}
	// The stored agent_defs Definition is the mergedDef JSON, which carries
	// sampling under the `sampling` key (config.Sampling's own json tags). We
	// mirror that exact shape here rather than depending on the unexported
	// mergedDef type from internal/tools/builtin.
	defBody := struct {
		Name     string           `json:"name"`
		Sampling *config.Sampling `json:"sampling,omitempty"`
	}{Name: "tuned-agent", Sampling: samp}
	defJSON, err := json.Marshal(defBody)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := src.AgentDefCreate(ctx, store.AgentDefRow{
		DefID:                  "def_tuned_1",
		Name:                   "tuned-agent",
		Version:                1,
		Definition:             json.RawMessage(defJSON),
		CreatedAt:              mustParseTime(t, "2026-06-11T00:00:00Z"),
		BootstrappedFromStatic: false, // runtime-created (breeder fork), not static yaml
	}); err != nil {
		t.Fatal(err)
	}

	// Capture → Export to the external-file byte form → Restore from those
	// bytes. This exercises BOTH "saved into snapshot" and "exported to
	// external snapshot file" in one chain.
	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("parse captured envelope: %v", err)
	}
	fileBytes, err := Export(&env)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if _, err := Restore(ctx, dst, fileBytes, RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	restored, err := dst.SnapshotReadAgentDefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 || restored[0].DefID != "def_tuned_1" {
		t.Fatalf("dst agent_defs = %+v, want one def_tuned_1", restored)
	}

	var got struct {
		Sampling *config.Sampling `json:"sampling"`
	}
	if err := json.Unmarshal(restored[0].Definition, &got); err != nil {
		t.Fatalf("unmarshal restored definition: %v", err)
	}
	if got.Sampling == nil {
		t.Fatal("restored definition dropped the sampling block entirely")
	}
	if got.Sampling.Temperature == nil {
		t.Fatal("restored sampling.temperature is nil — the deterministic 0.0 was lost")
	}
	if *got.Sampling.Temperature != 0.0 {
		t.Errorf("restored temperature = %v, want 0.0", *got.Sampling.Temperature)
	}
	if got.Sampling.TopP == nil || *got.Sampling.TopP != topP {
		t.Errorf("restored top_p = %v, want %v", got.Sampling.TopP, topP)
	}
	if got.Sampling.Seed == nil || *got.Sampling.Seed != seed {
		t.Errorf("restored seed = %v, want %v", got.Sampling.Seed, seed)
	}
	if len(got.Sampling.Stop) != 1 || got.Sampling.Stop[0] != "END" {
		t.Errorf("restored stop = %v, want [END]", got.Sampling.Stop)
	}
}

// TestRoundTrip_WithMCPServerDefs — v0.9.x dynamic MCP server defs
// survive capture+restore round-trip with their lineage / definition /
// active-pointer intact. Counterpart to TestRoundTrip_WithMemoryAndAgentDefs
// pinning the new substrate's snapshot contract.
func TestRoundTrip_WithMCPServerDefs(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()

	ctx := context.Background()

	// Seed src with a single dynamic MCP server registration + promote.
	def, err := src.MCPServerDefCreate(ctx, store.MCPServerDefRow{
		DefID:       "mcpdef_n8n_mailgun_v1",
		Name:        "n8n-mailgun",
		Version:     1,
		Definition:  json.RawMessage(`{"transport":"streamable-http","url":"https://example.test/mcp","headers":{},"description":"n8n test"}`),
		Description: "n8n test",
		CreatedAt:   mustParseTime(t, "2026-05-22T00:00:00Z"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.MCPServerDefSetActive(ctx, "", def.Name, def.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	result, err := Restore(ctx, dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.MCPServerDefsRestored != 1 {
		t.Errorf("MCPServerDefsRestored = %d, want 1", result.MCPServerDefsRestored)
	}
	if result.MCPServerDefActiveRestored != 1 {
		t.Errorf("MCPServerDefActiveRestored = %d, want 1", result.MCPServerDefActiveRestored)
	}

	rows, err := dst.SnapshotReadMCPServerDefs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].DefID != "mcpdef_n8n_mailgun_v1" {
		t.Errorf("dst mcp_server_defs = %+v", rows)
	}
	active, err := dst.SnapshotReadMCPServerDefActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].DefID != "mcpdef_n8n_mailgun_v1" {
		t.Errorf("dst mcp_server_def_active = %+v", active)
	}
}

// TestRestore_Idempotent_SecondCallNoDuplicates — restoring the same
// envelope twice produces the same end state. Catches a regression
// where SnapshotRestore* methods accidentally use plain INSERT
// instead of ON CONFLICT DO NOTHING.
func TestRestore_Idempotent_SecondCallNoDuplicates(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()

	ctx := context.Background()
	if err := src.MemorySet(ctx, "", store.MemoryScope("agent"), "a", "k", []byte(`"v"`), 0); err != nil {
		t.Fatal(err)
	}

	_, raw, _ := Capture(ctx, src, CaptureOptions{})

	// First restore.
	r1, err := Restore(ctx, dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatalf("first Restore: %v", err)
	}
	if r1.MemoryRestored != 1 {
		t.Errorf("first MemoryRestored = %d, want 1", r1.MemoryRestored)
	}

	// Second restore — must succeed AND not change end state.
	r2, err := Restore(ctx, dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatalf("second Restore: %v", err)
	}
	// SnapshotRestore* methods return (inserted bool, error) — on a
	// re-restore the INSERTs all hit ON CONFLICT DO NOTHING and report
	// rows_affected=0, so the counters reflect actual writes (0) and
	// not attempted writes (1). This is the PR #131 review fix.
	if r2.MemoryRestored != 0 {
		t.Errorf("second restore MemoryRestored = %d, want 0 (no new rows written)", r2.MemoryRestored)
	}

	mem, _ := dst.SnapshotReadMemory(ctx)
	if len(mem) != 1 {
		t.Errorf("after second restore: %d memory rows, want 1 (idempotent)", len(mem))
	}
}

// TestRestore_RejectsNewerVersion — a snapshot with a section version
// newer than CurrentVersion is refused with
// *migrations.ErrSnapshotVersionTooNew.
func TestRestore_RejectsNewerVersion(t *testing.T) {
	dst, dstClose := newTestStore(t)
	defer dstClose()

	// Hand-construct an envelope where memory.version = "9.99".
	envBytes := []byte(`{
		"schema_version": 1,
		"created_at": "2026-05-18T00:00:00Z",
		"sections": {
			"memory": {"version": "9.99", "entries": []}
		}
	}`)

	_, err := Restore(context.Background(), dst, envBytes, RestoreOptions{})
	if err == nil {
		t.Fatal("expected version-rejection error, got nil")
	}
	var tooNew *migrations.ErrSnapshotVersionTooNew
	if !errors.As(err, &tooNew) {
		t.Errorf("err = %v, want *ErrSnapshotVersionTooNew", err)
	}
	if tooNew.Section != "memory" {
		t.Errorf("Section = %q, want memory", tooNew.Section)
	}
	if tooNew.SnapshotVersion != "9.99" {
		t.Errorf("SnapshotVersion = %q", tooNew.SnapshotVersion)
	}
}

// TestRestore_RejectsNewerEnvelopeSchema — envelope-level
// schema_version > reader is refused before section decode.
func TestRestore_RejectsNewerEnvelopeSchema(t *testing.T) {
	dst, dstClose := newTestStore(t)
	defer dstClose()
	envBytes := []byte(`{"schema_version": 99, "created_at": "2026-05-18T00:00:00Z", "sections": {}}`)
	_, err := Restore(context.Background(), dst, envBytes, RestoreOptions{})
	if err == nil {
		t.Fatal("expected error on schema_version=99, got nil")
	}
	if !strings.Contains(err.Error(), "schema_version 99") {
		t.Errorf("err = %v, want 'schema_version 99' in message", err)
	}
}

// TestRestore_SynthesizesSessionForPausedRun — the load-bearing
// session FK synthesis test. A snapshot with a paused_run referencing
// a session_id NOT in the snapshot must NOT fail; restore creates
// a synthetic session and counts it in RestoreResult.
func TestRestore_SynthesizesSessionForPausedRun(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	// On src, create a session + run, flip the run to paused.
	sess, _ := src.CreateSession(ctx, "t", "qa", "user1")
	run, _ := src.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "user1"})
	_ = src.SetRunPauseState(ctx, run.ID, store.PauseStatePaused)

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Restore into a fresh dst (no sessions exist there).
	result, err := Restore(ctx, dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatalf("Restore failed (FK on session_id?): %v", err)
	}
	if result.PausedRunsRestored != 1 {
		t.Errorf("PausedRunsRestored = %d, want 1", result.PausedRunsRestored)
	}

	// The session was carried over by the envelope's session_id —
	// when the snapshot carries a real session_id (sess.ID), restore
	// uses it and synthesizes a session row with that ID. The
	// synthesized session row exists in dst.
	dstSess, err := dst.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("session %s not in dst: %v", sess.ID, err)
	}
	if dstSess.ID != sess.ID {
		t.Errorf("restored session ID = %q, want %q", dstSess.ID, sess.ID)
	}

	// And the run is present with pause_state='paused'.
	paused, _ := dst.ListPausedRuns(ctx)
	if len(paused) != 1 {
		t.Fatalf("dst paused runs = %d, want 1", len(paused))
	}
	if paused[0].ID != run.ID {
		t.Errorf("paused run id = %q, want %q", paused[0].ID, run.ID)
	}
}

// TestRoundTrip_PreservesParentContext pins the v0.12.x contract that a
// paused run's opaque tracking lineage survives pause→snapshot→restore.
// Regression: the PausedRunEntry carried no ParentContext field, so the
// SnapshotRestoreRun parent_context write was dead and the lineage was
// lost on restore — exactly the long-running runs the feature targets.
func TestRoundTrip_PreservesParentContext(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	pc := &store.ParentContext{RootAgentRunID: "run_root", FunctionKey: "cv-batch", TierAtRun: "pro"}
	sess, _ := src.CreateSession(ctx, "t", "qa", "user1")
	run, _ := src.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "user1", ParentContext: pc})
	_ = src.SetRunPauseState(ctx, run.ID, store.PauseStatePaused)

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	got, err := dst.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun on dst: %v", err)
	}
	if got.ParentContext == nil || !reflect.DeepEqual(got.ParentContext, pc) {
		t.Errorf("restored ParentContext = %+v, want %+v", got.ParentContext, pc)
	}
}

// A message awaiting its channel's hooks survives a snapshot as one: under its
// own tenant, still at the hook instant, and with the context the hook worker
// needs (the governing tenant, the origin, the publisher's deliver_at). The
// entry used to carry none of these, so it restored into the shared tenant.
func TestRoundTrip_PreservesAMessageAwaitingHooks(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	requested := time.Now().Add(time.Hour).Truncate(time.Microsecond)
	if _, _, err := src.ChannelPublish(ctx, store.ChannelMessage{
		ID:                 store.MintChannelMessageID(time.Now()),
		Channel:            "inbox",
		TenantID:           "acme",
		Scope:              store.MemoryScopeUser,
		ScopeID:            "u1",
		Payload:            json.RawMessage(`{"n":1}`),
		PublishedAt:        time.Now(),
		VisibleAt:          store.ChannelHookHeldVisibleAt(),
		Origin:             "starter_sink",
		HookTenant:         "acme",
		RequestedVisibleAt: requested,
	}, 0); err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	now := time.Now()
	w, err := dst.ChannelHookClaim(ctx, "worker", now, now.Add(time.Minute), 10, store.ChannelHookShare{})
	if err != nil || len(w) != 1 {
		t.Fatalf("claim on dst: %d messages (err %v), want the one awaiting hooks", len(w), err)
	}
	m := w[0].Message
	if m.TenantID != "acme" || m.Origin != "starter_sink" || m.HookTenant != "acme" || !m.RequestedVisibleAt.Equal(requested) {
		t.Errorf("restored tenant=%q origin=%q hook_tenant=%q requested=%v", m.TenantID, m.Origin, m.HookTenant, m.RequestedVisibleAt)
	}
}

// TestRoundTrip_PreservesInteractiveFlag pins F42 / RFC X Phase 2: a paused
// interactive run's `interactive` flag survives pause→snapshot→restore, so the
// run re-dispatches with the correct park-at-end_turn (vs run-to-completion)
// semantics on the target instance. Without the flag captured + restored, a
// resumed interactive session would silently become a batch run.
func TestRoundTrip_PreservesInteractiveFlag(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	sess, _ := src.CreateSession(ctx, "t", "qa", "user1")
	run, err := src.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_int", UserID: "user1", Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	got, err := dst.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun on dst: %v", err)
	}
	if !got.Interactive {
		t.Error("interactive flag lost across pause→snapshot→restore")
	}
}

// A paused run and its synthesized session restore under the run's own
// tenant, so the restored run is not hidden from that tenant's filtered reads
// nor resumed under the shared one. The entry carried no tenant, so both
// landed in "".
func TestRoundTrip_PreservesRunTenant(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	sess, _ := src.CreateSession(ctx, "acme", "qa", "alice")
	run, err := src.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_acme", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	got, err := dst.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun on dst: %v", err)
	}
	if got.TenantID != "acme" {
		t.Errorf("restored run's tenant = %q, want acme", got.TenantID)
	}
	gotSess, err := dst.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession on dst: %v", err)
	}
	if gotSess.TenantID != "acme" {
		t.Errorf("restored session's tenant = %q, want acme", gotSess.TenantID)
	}
}

// A paused run's operator-key restriction and isolation survive a restore.
// Resume has no principal to re-derive them from and reads them off the row,
// so a restored run that lost them resumed able to spend the operator's key
// and outside its data-scope confinement.
func TestRoundTrip_PreservesRunConfinement(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	sess, _ := src.CreateSession(ctx, "acme", "qa", "alice")
	run, err := src.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: "a_confined", UserID: "alice", TenantID: "acme",
		OperatorKeyRestricted: true, Isolated: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !run.OperatorKeyRestricted || !run.Isolated {
		t.Fatalf("setup: source run restricted=%v isolated=%v, want both", run.OperatorKeyRestricted, run.Isolated)
	}
	if err := src.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	got, err := dst.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun on dst: %v", err)
	}
	if !got.OperatorKeyRestricted {
		t.Error("operator-key restriction lost across pause→snapshot→restore")
	}
	if !got.Isolated {
		t.Error("isolation lost across pause→snapshot→restore")
	}
}

// A snapshot taken before a paused run carried its tenant still restores: the
// run takes the tenant of the session it restores into — the target store's
// own row when it has one, else the synthesized session's shared "".
func TestRestore_RunWithoutTenantTakesItsSessionsTenant(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	ctx := context.Background()

	sess, _ := src.CreateSession(ctx, "acme", "qa", "alice")
	run, err := src.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_old", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw = withoutPausedRunTenant(t, raw)

	t.Run("session already in the target", func(t *testing.T) {
		dst, dstClose := newTestStore(t)
		defer dstClose()
		if _, err := dst.SnapshotRestoreSession(ctx, store.Session{ID: sess.ID, TenantID: "acme", Agent: "qa", UserID: "alice"}); err != nil {
			t.Fatal(err)
		}
		if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
			t.Fatalf("Restore: %v", err)
		}
		got, err := dst.GetRun(ctx, run.ID)
		if err != nil {
			t.Fatalf("GetRun on dst: %v", err)
		}
		if got.TenantID != "acme" {
			t.Errorf("restored run's tenant = %q, want its session's acme", got.TenantID)
		}
	})
	t.Run("session synthesized", func(t *testing.T) {
		dst, dstClose := newTestStore(t)
		defer dstClose()
		if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
			t.Fatalf("Restore: %v", err)
		}
		got, err := dst.GetRun(ctx, run.ID)
		if err != nil {
			t.Fatalf("GetRun on dst: %v", err)
		}
		if got.TenantID != "" {
			t.Errorf("restored run's tenant = %q, want the shared tenant", got.TenantID)
		}
	})
}

// withoutPausedRunTenant rewrites an envelope as a snapshot taken before the
// paused-run entry carried tenant_id, failing if there was nothing to strip.
func withoutPausedRunTenant(t *testing.T, raw []byte) []byte {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	sections := env["sections"].(map[string]any)
	paused := sections["paused_runs"].(map[string]any)
	stripped := 0
	for _, e := range paused["entries"].([]any) {
		entry := e.(map[string]any)
		if _, ok := entry["tenant_id"]; ok {
			delete(entry, "tenant_id")
			stripped++
		}
	}
	if stripped == 0 {
		t.Fatal("the captured envelope has no paused-run tenant_id to strip; the old-format case would prove nothing")
	}
	// The checksum covers the body; drop it as a pre-checksum snapshot would.
	delete(env, "checksum")
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A paused sub-agent keeps its link to the run that spawned it across a
// restore, even when that parent is in neither the snapshot (it was not
// paused) nor the target: the link is an id, not a reference the restore can
// resolve. The entry carried no parent run, so the restored row had none.
func TestRoundTrip_PreservesParentRunID(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	sess, _ := src.CreateSession(ctx, "acme", "qa", "alice")
	child, err := src.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: "a_child", ParentAgentID: "a_parent", ParentRunID: "r_parent_not_paused",
		UserID: "alice", TenantID: "acme",
	})
	if err != nil {
		t.Fatal(err)
	}
	if child.ParentRunID != "r_parent_not_paused" {
		t.Fatalf("setup: source run's parent run = %q, want r_parent_not_paused", child.ParentRunID)
	}
	if err := src.SetRunPauseState(ctx, child.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	got, err := dst.GetRun(ctx, child.ID)
	if err != nil {
		t.Fatalf("GetRun on dst: %v", err)
	}
	if got.ParentRunID != "r_parent_not_paused" {
		t.Errorf("restored run's parent run = %q, want r_parent_not_paused", got.ParentRunID)
	}
	if got.ParentAgentID != "a_parent" {
		t.Errorf("restored run's parent agent = %q, want a_parent", got.ParentAgentID)
	}
}

// A paused run's transcript restores whole and in captured order onto a target
// that already has history. Restore wrote each event under the SOURCE's seq —
// the events table's global key — so every captured event that collided with
// one of the target's own rows was dropped, with no count and no warning.
func TestRestore_PausedRunTranscriptLandsWholeOnATargetWithHistory(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	sess, _ := src.CreateSession(ctx, "acme", "qa", "alice")
	run, err := src.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_paused", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	const captured = 4
	payload := func(i int) string {
		if i == 2 {
			return `{"type":"review_verdict","review_verdict":{"verdict":"sent_back","round":1,"at":"2027-01-02T03:04:05.000006Z"}}`
		}
		return fmt.Sprintf(`{"turn":%d}`, i)
	}
	for i := 0; i < captured; i++ {
		typ := "text"
		if i == 2 {
			typ = "review_verdict"
		}
		if err := src.AppendEvent(ctx, run.ID, typ, []byte(payload(i))); err != nil {
			t.Fatal(err)
		}
	}
	verdict := store.RunVerdict{RunID: run.ID, Round: 1, Verdict: "sent_back", At: time.Date(2027, 1, 2, 3, 4, 5, 6000, time.UTC), RuledBy: "carol", RuledByTenant: "acme"}
	if err := src.RunVerdictPut(ctx, verdict); err != nil {
		t.Fatal(err)
	}
	if err := src.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "carol") {
		t.Error("the snapshot names who ruled")
	}

	// The target has been running: its own events hold the low seqs the
	// source's transcript also used.
	osess, _ := dst.CreateSession(ctx, "other", "qa", "bob")
	other, err := dst.CreateRun(ctx, osess.ID, store.RunIdentity{AgentID: "a_other", UserID: "bob", TenantID: "other"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if err := dst.AppendEvent(ctx, other.ID, "text", []byte(`{"other":true}`)); err != nil {
			t.Fatal(err)
		}
	}

	res, err := Restore(ctx, dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.TranscriptEventsRestored != captured {
		t.Errorf("TranscriptEventsRestored = %d, want %d (warnings %v)", res.TranscriptEventsRestored, captured, res.Warnings)
	}
	evs, err := dst.GetRunEventsSince(ctx, run.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != captured {
		t.Fatalf("the restored run has %d events on the target, want %d", len(evs), captured)
	}
	for i, e := range evs {
		if want := payload(i); string(e.Payload) != want {
			t.Errorf("restored event %d = %s, want %s", i, e.Payload, want)
		}
	}
	// Its verdicts come back too, without who gave them.
	verdict.RuledBy, verdict.RuledByTenant = "", ""
	if got, err := dst.RunVerdictsOf(ctx, []string{run.ID}); err != nil || !reflect.DeepEqual(got[run.ID], []store.RunVerdict{verdict}) {
		t.Errorf("restored verdicts = %+v, %v, want %+v", got, err, verdict)
	}
	if others, _ := dst.GetRunEventsSince(ctx, other.ID, 0, 100); len(others) != 6 {
		t.Errorf("the target's own run has %d events after the restore, want 6", len(others))
	}

	// Restoring the same snapshot again writes no second copy, and says so.
	res2, err := Restore(ctx, dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatalf("second Restore: %v", err)
	}
	if res2.TranscriptEventsRestored != 0 {
		t.Errorf("second restore TranscriptEventsRestored = %d, want 0", res2.TranscriptEventsRestored)
	}
	if again, _ := dst.GetRunEventsSince(ctx, run.ID, 0, 100); len(again) != captured {
		t.Errorf("after a re-restore the run has %d events, want %d", len(again), captured)
	}
	warned := false
	for _, w := range res2.Warnings {
		if strings.Contains(w, run.ID) && strings.Contains(w, "not written") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("the re-restore wrote none of %s's %d captured events without a warning: %v", run.ID, captured, res2.Warnings)
	}
}

// A snapshot taken before a paused run carried its parent run still restores,
// with no parent run on the restored row — what every restore wrote before.
func TestRestore_RunWithoutParentRunIDRestoresWithNone(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	sess, _ := src.CreateSession(ctx, "acme", "qa", "alice")
	child, err := src.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: "a_old_child", ParentRunID: "r_parent", UserID: "alice", TenantID: "acme",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.SetRunPauseState(ctx, child.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw = withoutPausedRunField(t, raw, "parent_run_id")

	res, err := Restore(ctx, dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.PausedRunsRestored != 1 {
		t.Fatalf("paused runs restored = %d, want 1 (warnings: %v)", res.PausedRunsRestored, res.Warnings)
	}
	got, err := dst.GetRun(ctx, child.ID)
	if err != nil {
		t.Fatalf("GetRun on dst: %v", err)
	}
	if got.ParentRunID != "" {
		t.Errorf("restored run's parent run = %q, want none", got.ParentRunID)
	}
}

// withoutPausedRunField rewrites an envelope as a snapshot taken before the
// paused-run entry carried key, failing if there was nothing to strip.
func withoutPausedRunField(t *testing.T, raw []byte, key string) []byte {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	sections := env["sections"].(map[string]any)
	paused := sections["paused_runs"].(map[string]any)
	stripped := 0
	for _, e := range paused["entries"].([]any) {
		entry := e.(map[string]any)
		if _, ok := entry[key]; ok {
			delete(entry, key)
			stripped++
		}
	}
	if stripped == 0 {
		t.Fatalf("the captured envelope has no paused-run %s to strip; the old-format case would prove nothing", key)
	}
	// The checksum covers the body; drop it as a pre-checksum snapshot would.
	delete(env, "checksum")
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// publishChannelBatch publishes n messages on one channel keyspace and returns
// the cursor positioned just after each (cursors[i] acks message i).
func publishChannelBatch(t *testing.T, s store.Store, tenantID, channel string, scope store.MemoryScope, scopeID string, n int) []string {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: channel, TenantID: tenantID, Scope: scope, ScopeID: scopeID,
			Payload: json.RawMessage(`{}`),
		}, 0); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond) // distinct visible_at, so the cursors order
	}
	msgs, _, err := s.ChannelSubscribe(ctx, tenantID, channel, scope, scopeID, "", n)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != n {
		t.Fatalf("setup: %s read %d messages, want %d", tenantID, len(msgs), n)
	}
	cursors := make([]string, n)
	for i, m := range msgs {
		cursors[i] = store.EncodeChannelCursor(m.VisibleAt, m.ID)
	}
	return cursors
}

// Two subscribers holding a cursor on the same (channel, scope, scope_id) in
// different tenants each resume from their own position after a restore. The
// cursor entry carried no tenant, so both restored into the shared tenant: the
// second was dropped on the key collision and its subscriber resumed from the
// wrong place — from the oldest message on a tenant's own channel, from the
// operator's position on a global one.
func TestRoundTrip_ChannelCursorsKeepTheirTenant(t *testing.T) {
	cases := []struct {
		name    string
		scope   store.MemoryScope
		scopeID string
		// Each subscriber's tenant and the tenant its messages are published
		// under: a tenant's own keyspace, or the operator layer a global
		// channel's subscribers all read.
		tenants   [2]string
		publishIn [2]string
	}{
		{"user scope, two tenants", store.MemoryScopeUser, "alice", [2]string{"acme", "globex"}, [2]string{"acme", "globex"}},
		{"global scope, operator and tenant", store.MemoryScopeGlobal, "", [2]string{store.ChannelOperatorTenant, "acme"}, [2]string{store.ChannelOperatorTenant, store.ChannelOperatorTenant}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, srcClose := newTestStore(t)
			defer srcClose()
			dst, dstClose := newTestStore(t)
			defer dstClose()
			ctx := context.Background()

			const n = 3
			var cursors [2][]string
			cursors[0] = publishChannelBatch(t, src, tc.publishIn[0], "news", tc.scope, tc.scopeID, n)
			if tc.publishIn[1] == tc.publishIn[0] {
				cursors[1] = cursors[0] // one stream both subscribers read
			} else {
				cursors[1] = publishChannelBatch(t, src, tc.publishIn[1], "news", tc.scope, tc.scopeID, n)
			}
			// Subscriber i has read i+1 messages: the two positions differ.
			for i, tenant := range tc.tenants {
				if err := src.ChannelAck(ctx, tenant, "news", tc.scope, tc.scopeID, cursors[i][i]); err != nil {
					t.Fatalf("ack as %q: %v", tenant, err)
				}
			}

			_, raw, err := Capture(ctx, src, CaptureOptions{})
			if err != nil {
				t.Fatal(err)
			}
			res, err := Restore(ctx, dst, raw, RestoreOptions{})
			if err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if res.ChannelCursorsRestored != 2 {
				t.Errorf("channel cursors restored = %d, want 2 (warnings: %v)", res.ChannelCursorsRestored, res.Warnings)
			}

			for i, tenant := range tc.tenants {
				got, err := dst.ChannelCommittedCursor(ctx, tenant, "news", tc.scope, tc.scopeID)
				if err != nil {
					t.Fatal(err)
				}
				if got != cursors[i][i] {
					t.Errorf("tenant %q committed cursor = %q, want its own %q", tenant, got, cursors[i][i])
				}
				// The subscriber picks up where it left off: only the
				// messages after its own position.
				msgs, _, err := dst.ChannelSubscribe(ctx, tenant, "news", tc.scope, tc.scopeID, got, 10)
				if err != nil {
					t.Fatal(err)
				}
				if want := n - (i + 1); len(msgs) != want {
					t.Errorf("tenant %q resumed with %d messages, want %d", tenant, len(msgs), want)
				}
			}
		})
	}
}

// A snapshot taken before the cursor entry carried its tenant restores each
// cursor into the operator layer "", as it always did: the envelope holds
// nothing else that names the subscriber's tenant.
func TestRestore_ChannelCursorWithoutTenantRestoresIntoOperatorLayer(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	cursors := publishChannelBatch(t, src, "acme", "news", store.MemoryScopeUser, "alice", 2)
	if err := src.ChannelAck(ctx, "acme", "news", store.MemoryScopeUser, "alice", cursors[0]); err != nil {
		t.Fatal(err)
	}
	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw = withoutChannelCursorTenant(t, raw)
	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	got, err := dst.SnapshotReadChannelCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].TenantID != store.ChannelOperatorTenant || got[0].Cursor != cursors[0] {
		t.Errorf("restored cursors = %+v, want the one cursor in the operator layer", got)
	}
}

// withoutChannelCursorTenant rewrites an envelope as a snapshot taken before
// the channel cursor entry carried tenant_id, failing if there was nothing to
// strip.
func withoutChannelCursorTenant(t *testing.T, raw []byte) []byte {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	sections := env["sections"].(map[string]any)
	channels := sections["channels"].(map[string]any)
	stripped := 0
	for _, c := range channels["cursors"].([]any) {
		entry := c.(map[string]any)
		if _, ok := entry["tenant_id"]; ok {
			delete(entry, "tenant_id")
			stripped++
		}
	}
	if stripped == 0 {
		t.Fatal("the captured envelope has no channel cursor tenant_id to strip; the old-format case would prove nothing")
	}
	// The checksum covers the body; drop it as a pre-checksum snapshot would.
	delete(env, "checksum")
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRestore_DropsEmbeddingFieldOnPhase1 — restoring a hand-crafted
// envelope where memory.entries[].embedding is populated (simulating
// a Phase-2-captured snapshot) on a Phase-1 reader silently drops
// the embedding payload. The memory row IS restored; only the
// embedding side is skipped.
func TestRestore_DropsEmbeddingFieldOnPhase1(t *testing.T) {
	dst, dstClose := newTestStore(t)
	defer dstClose()

	envBytes := []byte(`{
		"schema_version": 1,
		"created_at": "2026-05-18T00:00:00Z",
		"sections": {
			"memory": {
				"version": "1.0",
				"entries": [
					{
						"scope": "agent",
						"scope_id": "a1",
						"key": "k",
						"value": "v",
						"created_at": "2026-05-18T00:00:00Z",
						"updated_at": "2026-05-18T00:00:00Z",
						"embedding": {
							"provider": "openai",
							"model":    "text-embedding-3-large",
							"dimension": 1536,
							"vector":   "AAAA",
							"embed_text": "hello",
							"created_at": "2026-05-18T00:00:00Z"
						}
					}
				]
			}
		}
	}`)

	ctx := context.Background()
	result, err := Restore(ctx, dst, envBytes, RestoreOptions{})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if result.MemoryRestored != 1 {
		t.Errorf("MemoryRestored = %d, want 1", result.MemoryRestored)
	}
	mem, _ := dst.SnapshotReadMemory(ctx)
	if len(mem) != 1 {
		t.Errorf("dst memory rows = %d, want 1", len(mem))
	}
	// Embedding silently dropped — Phase 1 has no MemoryEmbedSet
	// method. Phase 2 will pick up the field from re-deserialised
	// memory.entries[].embedding and write to memory_embeddings.
}

// TestRestore_MissingSectionsTolerated — an envelope with only
// a subset of sections restores those sections + leaves the rest
// empty.
func TestRestore_MissingSectionsTolerated(t *testing.T) {
	dst, dstClose := newTestStore(t)
	defer dstClose()
	// Only memory, nothing else.
	envBytes := []byte(`{
		"schema_version": 1,
		"created_at": "2026-05-18T00:00:00Z",
		"sections": {
			"memory": {
				"version": "1.0",
				"entries": [
					{"scope":"agent","scope_id":"a","key":"k","value":"v","created_at":"2026-05-18T00:00:00Z","updated_at":"2026-05-18T00:00:00Z","embedding":null}
				]
			}
		}
	}`)
	result, err := Restore(context.Background(), dst, envBytes, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.MemoryRestored != 1 {
		t.Errorf("MemoryRestored = %d, want 1", result.MemoryRestored)
	}
	if result.AgentDefsRestored != 0 || result.PausedRunsRestored != 0 {
		t.Errorf("non-zero counts for missing sections: %+v", result)
	}
}

// TestRestore_InteractionHistorySkippedByDefault — when
// IncludeHistory=false (default) any interaction_history section in
// the envelope is skipped with a warning.
func TestRestore_InteractionHistorySkippedByDefault(t *testing.T) {
	dst, dstClose := newTestStore(t)
	defer dstClose()
	envBytes := []byte(`{
		"schema_version": 1,
		"created_at": "2026-05-18T00:00:00Z",
		"sections": {
			"interaction_history": {
				"version": "1.0",
				"since_ts": "2026-05-17T00:00:00Z",
				"events": []
			}
		}
	}`)
	result, err := Restore(context.Background(), dst, envBytes, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.InteractionHistoryRestored != 0 {
		t.Errorf("InteractionHistoryRestored = %d, want 0 (default skip)", result.InteractionHistoryRestored)
	}
	// Warning surfaced for operator visibility.
	found := false
	for _, w := range result.Warnings {
		if strings.Contains(w, "interaction_history") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("warnings do not mention interaction_history skip: %v", result.Warnings)
	}
}

// TestRestore_ForceProbeInvoked — when ForceProbe is set, restore
// calls it after section writes.
func TestRestore_ForceProbeInvoked(t *testing.T) {
	dst, dstClose := newTestStore(t)
	defer dstClose()

	called := false
	opts := RestoreOptions{
		ForceProbe: func(ctx context.Context) {
			called = true
		},
	}
	envBytes := []byte(`{"schema_version": 1, "created_at": "2026-05-18T00:00:00Z", "sections": {}}`)
	_, err := Restore(context.Background(), dst, envBytes, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Error("ForceProbe not invoked")
	}
}

// TestExport_RoundTripsThroughCanonical — Export produces canonical
// JSON bytes that re-parse into the same Envelope struct.
func TestExport_RoundTripsThroughCanonical(t *testing.T) {
	env := &Envelope{
		SchemaVersion: 1,
		CreatedAt:     mustParseTime(t, "2026-05-18T10:00:00Z"),
		Sections: Sections{
			Memory: MemorySection{Version: "1.0", Entries: []MemoryEntry{}},
		},
	}
	bytes, err := Export(env)
	if err != nil {
		t.Fatal(err)
	}
	var rt Envelope
	if err := json.Unmarshal(bytes, &rt); err != nil {
		t.Fatalf("round-trip Unmarshal: %v", err)
	}
	if rt.SchemaVersion != env.SchemaVersion {
		t.Errorf("SchemaVersion mismatch")
	}
}

// TestExport_NilEnvelopeRefused — defensive.
func TestExport_NilEnvelopeRefused(t *testing.T) {
	_, err := Export(nil)
	if err == nil {
		t.Error("Export(nil) accepted")
	}
}

// TestRestore_NilStoreRefused — defensive.
func TestRestore_NilStoreRefused(t *testing.T) {
	_, err := Restore(context.Background(), nil, []byte(`{}`), RestoreOptions{})
	if err == nil {
		t.Error("Restore(nil store) accepted")
	}
}

// TestRestore_EmptyBytesRefused — defensive.
func TestRestore_EmptyBytesRefused(t *testing.T) {
	dst, cleanup := newTestStore(t)
	defer cleanup()
	_, err := Restore(context.Background(), dst, nil, RestoreOptions{})
	if err == nil {
		t.Error("Restore(empty bytes) accepted")
	}
}

// assertEnvelopesStructurallyEqual compares two raw JSON envelopes
// for structural equality, ignoring fields that differ by design
// (created_at + snapshot ids). Returns an error describing the
// first difference found.
func assertEnvelopesStructurallyEqual(a, b []byte) error {
	var envA, envB Envelope
	if err := json.Unmarshal(a, &envA); err != nil {
		return err
	}
	if err := json.Unmarshal(b, &envB); err != nil {
		return err
	}
	if envA.SchemaVersion != envB.SchemaVersion {
		return errors.New("schema_version differs")
	}
	if len(envA.Sections.Memory.Entries) != len(envB.Sections.Memory.Entries) {
		return errors.New("memory entries count differs")
	}
	if len(envA.Sections.AgentDefs.Entries) != len(envB.Sections.AgentDefs.Entries) {
		return errors.New("agent_defs entries count differs")
	}
	return nil
}

// mustParseTime parses an RFC3339 timestamp or fails the test.
func mustParseTime(t *testing.T, s string) time.Time {
	t.Helper()
	tt, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("time.Parse(%q): %v", s, err)
	}
	return tt
}

// restampSectionChecksum recomputes the I4 integrity checksum over a
// (possibly mutated) but structurally valid snapshot document and writes it
// back, so the document is self-consistent again. Used by tests that
// deliberately mutate section CONTENT (e.g. a malformed embedding) and want
// Restore to reach the downstream warning path rather than reject on the
// digest. Lives here so package-internal tests can share it.
func restampSectionChecksum(t *testing.T, doc string) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatalf("restamp: parse: %v", err)
	}
	cs, err := json.Marshal(sectionChecksum(m["sections"]))
	if err != nil {
		t.Fatalf("restamp: marshal checksum: %v", err)
	}
	m["checksum"] = cs
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("restamp: marshal: %v", err)
	}
	return string(out)
}

// mkChecksumEnvelope builds a minimal envelope with one agent def, carrying a
// recognisable description for tamper tests.
func mkChecksumEnvelope(t *testing.T) Envelope {
	t.Helper()
	return Envelope{
		SchemaVersion: SchemaVersion,
		CreatedAt:     mustParseTime(t, "2026-01-01T00:00:00Z"),
		Sections: Sections{
			AgentDefs: AgentDefsSection{
				Version: SectionVersion,
				Entries: []AgentDefEntry{{
					DefID:       "d1",
					Name:        "alpha",
					Version:     1,
					Definition:  json.RawMessage(`{"model":"x"}`),
					Description: "ORIGINAL_DESCRIPTION_TOKEN",
					CreatedAt:   mustParseTime(t, "2026-01-01T00:00:00Z"),
				}},
			},
		},
	}
}

// TestExportRestore_ChecksumRoundTrip pins exp7 I4: Export stamps a
// sha256:<hex> checksum over the section bytes and Restore accepts the
// round-trip.
func TestExportRestore_ChecksumRoundTrip(t *testing.T) {
	env := mkChecksumEnvelope(t)
	raw, err := Export(&env)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if !strings.Contains(string(raw), `"checksum":"sha256:`) {
		t.Fatalf("Export output carries no sha256 checksum: %s", raw)
	}
	// Export must NOT mutate the caller's envelope.
	if env.Checksum != "" {
		t.Errorf("Export mutated caller's envelope Checksum = %q, want empty", env.Checksum)
	}

	dst, dstClose := newTestStore(t)
	defer dstClose()
	res, err := Restore(context.Background(), dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatalf("Restore of a valid checksummed snapshot failed: %v", err)
	}
	if res.AgentDefsRestored != 1 {
		t.Errorf("AgentDefsRestored = %d, want 1", res.AgentDefsRestored)
	}
}

// TestExportPretty_ClearsChecksumSoRestoreSucceeds is the exp7 regression for
// the pretty-export path. json.MarshalIndent re-indents the nested "sections"
// object, so a checksum stamped over the COMPACT section bytes (which every
// Capture/Export envelope carries) no longer matches the indented bytes —
// Restore hashes the document's section bytes and would reject a pretty doc as
// "truncated or tampered". ExportPretty therefore clears the checksum.
// Fail-before: with the checksum propagated into the pretty doc, this Restore
// fails with "checksum mismatch".
func TestExportPretty_ClearsChecksumSoRestoreSucceeds(t *testing.T) {
	env := mkChecksumEnvelope(t)
	// Simulate a fetched, stored snapshot: it carries the compact checksum
	// because Capture routes through Export, which stamps it.
	raw, err := Export(&env)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	var stored Envelope
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("unmarshal stored: %v", err)
	}
	if stored.Checksum == "" {
		t.Fatal("precondition: stored envelope should carry a checksum")
	}

	pretty, err := ExportPretty(&stored)
	if err != nil {
		t.Fatalf("ExportPretty: %v", err)
	}
	if strings.Contains(string(pretty), `"checksum"`) {
		t.Errorf("pretty export still carries a checksum (cannot survive re-indent): %s", pretty)
	}
	// Must not mutate the caller's envelope.
	if stored.Checksum == "" {
		t.Errorf("ExportPretty cleared the caller's Checksum; it must copy")
	}

	dst, dstClose := newTestStore(t)
	defer dstClose()
	res, err := Restore(context.Background(), dst, pretty, RestoreOptions{})
	if err != nil {
		t.Fatalf("ExportPretty -> Restore failed (stale checksum survived?): %v", err)
	}
	if res.AgentDefsRestored != 1 {
		t.Errorf("AgentDefsRestored = %d, want 1", res.AgentDefsRestored)
	}
}

// TestRestore_RejectsTamperedBodyWithStaleChecksum pins the integrity gate: a
// body mutated AFTER Export (without re-stamping) is rejected before any
// decode/insert.
func TestRestore_RejectsTamperedBodyWithStaleChecksum(t *testing.T) {
	env := mkChecksumEnvelope(t)
	raw, err := Export(&env)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	// Flip a section byte without recomputing the checksum.
	tampered := strings.Replace(string(raw), "ORIGINAL_DESCRIPTION_TOKEN", "TAMPERED_DESCRIPTION_XXXX", 1)
	if tampered == string(raw) {
		t.Fatal("tamper no-op — token not found in export")
	}

	dst, dstClose := newTestStore(t)
	defer dstClose()
	_, err = Restore(context.Background(), dst, []byte(tampered), RestoreOptions{})
	if err == nil {
		t.Fatal("Restore accepted a tampered body with a stale checksum")
	}
	if !strings.Contains(err.Error(), "checksum mismatch") {
		t.Errorf("err = %v, want a checksum mismatch", err)
	}
}

// TestRestore_LegacySnapshotWithoutChecksumStillRestores pins backward-compat:
// a snapshot captured before I4 (no checksum field) restores unchanged.
func TestRestore_LegacySnapshotWithoutChecksumStillRestores(t *testing.T) {
	env := mkChecksumEnvelope(t)
	// Marshal directly (NOT via Export) so the document carries no checksum —
	// the pre-I4 producer shape (env.Checksum == "" → omitempty drops it).
	legacy, err := json.Marshal(&env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(legacy), `"checksum"`) {
		t.Fatalf("legacy fixture unexpectedly carries a checksum: %s", legacy)
	}

	dst, dstClose := newTestStore(t)
	defer dstClose()
	res, err := Restore(context.Background(), dst, legacy, RestoreOptions{})
	if err != nil {
		t.Fatalf("Restore of a checksum-less (legacy) snapshot failed: %v", err)
	}
	if res.AgentDefsRestored != 1 {
		t.Errorf("AgentDefsRestored = %d, want 1", res.AgentDefsRestored)
	}
}

// TestSnapshotRestore_MemoryTemporalSurvivesRoundTrip — a fact's dates must
// survive capture → JSON → restore onto a different instance.
//
// This is the end-to-end form of the store-contract round trip, and it is the
// one that matches how the loss actually happened: an operator snapshots one
// instance and restores onto another. Before the fix, every leg dropped the
// three columns, so the destination held a corpus in which nothing was dated —
// and because zero means "undated", which is the honest state for most rows,
// nothing about the restored store looked wrong.
func TestSnapshotRestore_MemoryTemporalSurvivesRoundTrip(t *testing.T) {
	src, cleanupSrc := newTestStore(t)
	defer cleanupSrc()
	ctx := context.Background()

	observed := mustParseTime(t, "2023-07-07T19:56:00Z")
	validAt := mustParseTime(t, "2023-06-01T00:00:00Z")
	invalidAt := mustParseTime(t, "2023-08-01T00:00:00Z")

	if err := src.MemorySetTimed(ctx, "", store.MemoryScopeUser, "u1", "memory/fact/dated",
		json.RawMessage(`{"text":"dated"}`), 0, store.MemoryProvenance{},
		store.MemoryTimes{ObservedAt: observed, ValidAt: validAt, InvalidAt: invalidAt}); err != nil {
		t.Fatalf("MemorySetTimed dated: %v", err)
	}
	if err := src.MemorySetTimed(ctx, "", store.MemoryScopeUser, "u1", "memory/fact/undated",
		json.RawMessage(`{"text":"undated"}`), 0, store.MemoryProvenance{},
		store.MemoryTimes{}); err != nil {
		t.Fatalf("MemorySetTimed undated: %v", err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	// The archive itself must carry the dates, and must OMIT them for the
	// undated row — the omitempty half of the contract, which is what keeps an
	// undated snapshot byte-identical to a pre-change one.
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	byKey := map[string]MemoryEntry{}
	for _, e := range env.Sections.Memory.Entries {
		byKey[e.Key] = e
	}
	dated, ok := byKey["memory/fact/dated"]
	if !ok {
		t.Fatalf("dated row missing from the archive (%d entries)", len(env.Sections.Memory.Entries))
	}
	if dated.ObservedAt == nil || !dated.ObservedAt.UTC().Equal(observed) {
		t.Errorf("archive observed_at = %v, want %v", dated.ObservedAt, observed)
	}
	if dated.ValidAt == nil || !dated.ValidAt.UTC().Equal(validAt) {
		t.Errorf("archive valid_at = %v, want %v", dated.ValidAt, validAt)
	}
	if dated.InvalidAt == nil || !dated.InvalidAt.UTC().Equal(invalidAt) {
		t.Errorf("archive invalid_at = %v, want %v", dated.InvalidAt, invalidAt)
	}
	undated, ok := byKey["memory/fact/undated"]
	if !ok {
		t.Fatalf("undated row missing from the archive")
	}
	if undated.ObservedAt != nil || undated.ValidAt != nil || undated.InvalidAt != nil {
		t.Errorf("archive dated an UNDATED row: observed=%v valid=%v invalid=%v, want all absent",
			undated.ObservedAt, undated.ValidAt, undated.InvalidAt)
	}
	if strings.Contains(string(raw), `"observed_at":"0001-01-01`) {
		t.Error("archive serialised the ZERO instant as an observed_at — undated must be an " +
			"absent field, not year 1")
	}

	// Restore onto a fresh instance and read the dates back.
	dst, cleanupDst := newTestStore(t)
	defer cleanupDst()
	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	got, err := dst.MemoryGet(ctx, "", store.MemoryScopeUser, "u1", "memory/fact/dated")
	if err != nil {
		t.Fatalf("MemoryGet on the restored store: %v", err)
	}
	if !got.ObservedAt.UTC().Equal(observed) {
		t.Errorf("restored ObservedAt = %v, want %v", got.ObservedAt.UTC(), observed)
	}
	if !got.ValidAt.UTC().Equal(validAt) {
		t.Errorf("restored ValidAt = %v, want %v", got.ValidAt.UTC(), validAt)
	}
	if !got.InvalidAt.UTC().Equal(invalidAt) {
		t.Errorf("restored InvalidAt = %v, want %v", got.InvalidAt.UTC(), invalidAt)
	}
	gotUndated, err := dst.MemoryGet(ctx, "", store.MemoryScopeUser, "u1", "memory/fact/undated")
	if err != nil {
		t.Fatalf("MemoryGet undated on the restored store: %v", err)
	}
	if !gotUndated.ObservedAt.IsZero() || !gotUndated.ValidAt.IsZero() || !gotUndated.InvalidAt.IsZero() {
		t.Errorf("restored undated row reports observed=%v valid=%v invalid=%v, want all ZERO",
			gotUndated.ObservedAt, gotUndated.ValidAt, gotUndated.InvalidAt)
	}
}

// TestSnapshotRestore_MemoryWithoutTemporalFieldsRestoresUndated — an archive
// written BEFORE the temporal fields existed must still restore.
//
// The fields were added without a section-version bump precisely so this keeps
// working: a bump would make an older reader reject the memory section outright
// (ErrSnapshotVersionTooNew), so the cross-version path is carried by
// omitempty + the nil→zero decode instead. This test is that path — the JSON
// below is a v1.0 memory section with no observed_at/valid_at/invalid_at keys,
// and the row must come back undated rather than failing or landing on year 1.
func TestSnapshotRestore_MemoryWithoutTemporalFieldsRestoresUndated(t *testing.T) {
	dst, cleanup := newTestStore(t)
	defer cleanup()
	ctx := context.Background()

	raw := []byte(`{
	  "schema_version": 1,
	  "created_at": "2023-01-01T00:00:00Z",
	  "sections": {
	    "memory": {
	      "version": "1.0",
	      "entries": [
	        {
	          "scope": "user",
	          "scope_id": "legacy",
	          "key": "memory/fact/old",
	          "value": {"text":"from an older loomcycle"},
	          "created_at": "2023-01-01T00:00:00Z",
	          "updated_at": "2023-01-01T00:00:00Z",
	          "embedding": null
	        }
	      ]
	    }
	  }
	}`)

	res, err := Restore(ctx, dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatalf("Restore of a pre-temporal archive: %v", err)
	}
	if res.MemoryRestored != 1 {
		t.Fatalf("MemoryRestored = %d, want 1 (warnings: %v)", res.MemoryRestored, res.Warnings)
	}
	got, err := dst.MemoryGet(ctx, "", store.MemoryScopeUser, "legacy", "memory/fact/old")
	if err != nil {
		t.Fatalf("MemoryGet: %v", err)
	}
	if !got.ObservedAt.IsZero() || !got.ValidAt.IsZero() || !got.InvalidAt.IsZero() {
		t.Errorf("a pre-temporal archive restored to observed=%v valid=%v invalid=%v, want all "+
			"ZERO — absent must decode to undated, never to a fabricated date",
			got.ObservedAt, got.ValidAt, got.InvalidAt)
	}
	if !got.CreatedAt.UTC().Equal(mustParseTime(t, "2023-01-01T00:00:00Z")) {
		t.Errorf("CreatedAt = %v, want the archive's value", got.CreatedAt.UTC())
	}
}

// TestRoundTrip_PreservesRunConfig pins RFC DD Gap 1 across the snapshot
// boundary: a paused run's OWN configuration — the sampling, compaction,
// context and timeout values it started with, plus the caller's host narrowing
// — survives pause→snapshot→restore on another instance.
//
// The envelope is checked as JSON, not just via the store, because the snapshot
// is the portable artefact: a field that lives only in Go and never reaches the
// wire would restore on this instance and silently vanish on the next version.
func TestRoundTrip_PreservesRunConfig(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()

	// Opaque here by design — the snapshot package does not decode it, exactly
	// as it does not decode a transcript payload.
	// The spawn record nests the offering run's own record (a sub-run's
	// offered_overrides), which must survive as JSON inside JSON.
	cfg := json.RawMessage(`{"sampling":{"temperature":0.11},"run_timeout_seconds":45,"hosts":{"allowed_hosts":["api.example"],"has_list":true},` +
		`"spawn":{"volumes":{"active":false},"offered_overrides":{"record":{"interruption":{"enabled":true,"max_pending":1}},"agent_name":"qa","run_id":"r_root"}}}`)

	sess, _ := src.CreateSession(ctx, "t", "qa", "user1")
	run, err := src.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cfg", UserID: "user1", RunConfig: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"run_config"`) {
		t.Fatal("the captured envelope carries no run_config; the record never reaches the wire")
	}
	if !strings.Contains(string(raw), `api.example`) {
		t.Error("the captured envelope lost the run's host narrowing")
	}

	if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	got, err := dst.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun on dst: %v", err)
	}
	var want, have map[string]any
	if err := json.Unmarshal(cfg, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(got.RunConfig, &have); err != nil {
		t.Fatalf("restored run_config is not valid JSON (%q): %v", got.RunConfig, err)
	}
	if !reflect.DeepEqual(want, have) {
		t.Errorf("restored run_config = %#v, want %#v — the run would resume on its "+
			"definition's settings instead of its own", have, want)
	}
}

// TestCapture_CarriesNoPerRunSecret is RFC DD V7, asserted over a CAPTURED
// ENVELOPE rather than by reading the capture code.
//
// The carve-out it guards is a decision, not an oversight: a snapshot exists to
// move a run between deployments, so a per-run bearer inside one is a
// credential that travels. The capture code says so today; nothing said the
// BYTES agree, and nothing would notice a future field that changed the answer.
//
// It asserts on the SHAPE, not on planted secret values. A value search would
// be vacuous here — store.RunIdentity has no bearer field to plant one in, so
// searching a captured envelope for a token nobody stored proves only that
// nobody stored it. The shape is what can actually regress: a PausedRunEntry
// that grows a user_bearer serialises an empty one today and a real one on the
// first line that populates it.
func TestCapture_CarriesNoPerRunSecret(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	ctx := context.Background()

	sess, _ := src.CreateSession(ctx, "t", "qa", "user1")
	run, err := src.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: "a_secret", UserID: "user1",
		// The run's configuration record is the newest thing to travel in the
		// envelope and so the likeliest future carrier of something secret.
		RunConfig: json.RawMessage(`{"sampling":{"temperature":0.1}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Non-vacuity: the envelope must actually contain this run, or every
	// absence below is the absence of a capture rather than of a secret.
	if !strings.Contains(string(raw), run.ID) {
		t.Fatalf("the captured envelope does not contain run %s; the checks below would prove nothing", run.ID)
	}

	// 1. No field for a per-run secret, anywhere in the envelope.
	for _, field := range []string{"user_bearer", "user_credentials", "credential_value", "bearer_token"} {
		if strings.Contains(string(raw), field) {
			t.Errorf("the snapshot envelope has a %q field. Per-run secrets are deliberately not "+
				"captured; a field for one is where the value arrives next.", field)
		}
	}

	// 2. A paused run's captured key set is EXACTLY what it is supposed to be.
	// This is the part that catches a new field on the way in, rather than
	// after someone has already populated it with a token.
	var envelope struct {
		Sections struct {
			PausedRuns struct {
				Entries []map[string]json.RawMessage `json:"entries"`
			} `json:"paused_runs"`
		} `json:"sections"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	entries := envelope.Sections.PausedRuns.Entries
	if len(entries) != 1 {
		t.Fatalf("captured %d paused-run entries, want 1 — the key check below needs one to read", len(entries))
	}
	allowed := map[string]bool{
		"run_id": true, "agent_id": true, "parent_agent_id": true, "user_id": true,
		"user_tier": true, "agent": true, "agent_def_id": true, "session_id": true,
		"started_at": true, "model": true, "pause_state": true, "tenant_id": true, "interactive": true,
		"operator_key_restricted": true, "isolated": true, "parent_run_id": true,
		"parent_context": true, "run_config": true, "transcript_events": true,
		"transcript_error": true, "idempotency_key": true, "delivery_alt_key": true,
	}
	for k := range entries[0] {
		if !allowed[k] {
			t.Errorf("a paused-run entry carries an unreviewed field %q. Add it to the allowed "+
				"set only after deciding it is safe to put in a PORTABLE envelope — that is the "+
				"question this test exists to force.", k)
		}
	}
}

// A paused run's dedup keys cross the snapshot boundary, so a request retried
// against the instance the run was restored on finds the run instead of
// starting the work again. And when the target already has a run holding the
// key, the paused run still comes back — without the key, with a warning.
func TestRoundTrip_PreservesARunsDedupKeys(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	ctx := context.Background()

	sess, _ := src.CreateSession(ctx, "t", "qa", "user1")
	run, err := src.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: "a_keyed", UserID: "user1", TenantID: "t",
		IdempotencyKey: "run:t:user1:score-c1", DeliveryAltKey: "webhook:t:hook:alt-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"idempotency_key":"run:t:user1:score-c1"`, `"delivery_alt_key":"webhook:t:hook:alt-1"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("the captured envelope lacks %s", want)
		}
	}

	t.Run("an empty target", func(t *testing.T) {
		dst, dstClose := newTestStore(t)
		defer dstClose()
		if _, err := Restore(ctx, dst, raw, RestoreOptions{}); err != nil {
			t.Fatalf("Restore: %v", err)
		}
		got, found, err := dst.RunByIdempotencyKey(ctx, "run:t:user1:score-c1")
		if err != nil || !found || got.ID != run.ID {
			t.Fatalf("the restored run does not hold its key: %q, %v, %v", got.ID, found, err)
		}
		if got.DeliveryAltKey != "webhook:t:hook:alt-1" {
			t.Errorf("restored delivery_alt_key = %q", got.DeliveryAltKey)
		}
	})

	t.Run("a target where another run holds the key", func(t *testing.T) {
		dst, dstClose := newTestStore(t)
		defer dstClose()
		other, _ := dst.CreateSession(ctx, "t", "qa", "user1")
		holder, err := dst.CreateRun(ctx, other.ID, store.RunIdentity{AgentID: "a_holder", UserID: "user1", TenantID: "t", IdempotencyKey: "run:t:user1:score-c1"})
		if err != nil {
			t.Fatal(err)
		}
		res, err := Restore(ctx, dst, raw, RestoreOptions{})
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		got, err := dst.GetRun(ctx, run.ID)
		if err != nil {
			t.Fatalf("the paused run was not restored: %v", err)
		}
		if got.IdempotencyKey != "" || got.DeliveryAltKey != "" {
			t.Errorf("the restored run kept keys %q / %q that another run holds", got.IdempotencyKey, got.DeliveryAltKey)
		}
		if still, found, _ := dst.RunByIdempotencyKey(ctx, "run:t:user1:score-c1"); !found || still.ID != holder.ID {
			t.Errorf("the key moved off its holder: %q, %v", still.ID, found)
		}
		warned := false
		for _, w := range res.Warnings {
			warned = warned || (strings.Contains(w, run.ID) && strings.Contains(w, "dedup key"))
		}
		if !warned {
			t.Errorf("no warning names the run restored without its key: %v", res.Warnings)
		}
	})
}
