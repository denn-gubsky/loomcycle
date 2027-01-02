package retention

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// fakeStore embeds store.Store (nil) and overrides only the two methods the
// sweeper calls, so the sweeper's own logic (export-then-delete, dry-run,
// mode/export-dir gating) can be tested without a real backend. Any other
// interface method would panic on the nil embed — the sweeper never calls them.
type fakeStore struct {
	store.Store
	purgeable   map[string][]store.RetiredDefRef
	deleteCalls []deleteCall
}

type deleteCall struct {
	defType string
	ids     []string
}

func (f *fakeStore) ListPurgeableRetiredDefVersions(_ context.Context, defType string, _ time.Time, _, _ int) ([]store.RetiredDefRef, error) {
	return f.purgeable[defType], nil
}

func (f *fakeStore) DeleteDefVersions(_ context.Context, defType string, defIDs []string) (int, error) {
	f.deleteCalls = append(f.deleteCalls, deleteCall{defType: defType, ids: append([]string(nil), defIDs...)})
	return len(defIDs), nil
}

func agentRefs(ids ...string) []store.RetiredDefRef {
	out := make([]store.RetiredDefRef, len(ids))
	for i, id := range ids {
		out[i] = store.RetiredDefRef{
			DefType:    "agent",
			DefID:      id,
			Name:       "a",
			Version:    i + 1,
			Definition: json.RawMessage(`{"model":"x"}`),
			CreatedAt:  time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC),
		}
	}
	return out
}

var quietLogger = slog.New(slog.DiscardHandler)

// TestSweeper_DryRunDeletesNothing: DryRun counts purgeable versions but never
// calls DeleteDefVersions.
func TestSweeper_DryRunDeletesNothing(t *testing.T) {
	fs := &fakeStore{purgeable: map[string][]store.RetiredDefRef{"agent": agentRefs("d1", "d2")}}
	sw := New(fs, Config{DefsMode: "prune", DryRun: true, Logger: quietLogger})
	res, err := sw.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Total != 2 || res.PerType["agent"] != 2 {
		t.Errorf("res = %+v, want total 2 / agent 2", res)
	}
	if len(fs.deleteCalls) != 0 {
		t.Errorf("dry-run issued %d delete call(s), want 0", len(fs.deleteCalls))
	}
}

// TestSweeper_ExportPruneWritesFilesThenDeletes: each version is written to
// ExportDir as JSON before it is deleted.
func TestSweeper_ExportPruneWritesFilesThenDeletes(t *testing.T) {
	dir := t.TempDir()
	fs := &fakeStore{purgeable: map[string][]store.RetiredDefRef{"agent": agentRefs("d1", "d2")}}
	sw := New(fs, Config{DefsMode: "export+prune", ExportDir: dir, Logger: quietLogger})
	res, err := sw.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Total != 2 {
		t.Errorf("res.Total = %d, want 2", res.Total)
	}
	// Files written under <dir>/2026-07-01/agent/<id>.json.
	for _, id := range []string{"d1", "d2"} {
		p := filepath.Join(dir, "2026-07-01", "agent", id+".json")
		blob, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read export %s: %v", p, err)
		}
		var ref store.RetiredDefRef
		if err := json.Unmarshal(blob, &ref); err != nil {
			t.Fatalf("export %s not valid RetiredDefRef JSON: %v", p, err)
		}
		if ref.DefID != id {
			t.Errorf("export %s has def_id %q", p, ref.DefID)
		}
	}
	// And the delete followed the export.
	if len(fs.deleteCalls) != 1 || len(fs.deleteCalls[0].ids) != 2 {
		t.Fatalf("delete calls = %+v, want one call of 2 ids", fs.deleteCalls)
	}
}

// TestSweeper_ExportPruneWithoutExportDirDisabled: export+prune with no
// ExportDir is a no-op (never delete a version we can't export).
func TestSweeper_ExportPruneWithoutExportDirDisabled(t *testing.T) {
	fs := &fakeStore{purgeable: map[string][]store.RetiredDefRef{"agent": agentRefs("d1")}}
	sw := New(fs, Config{DefsMode: "export+prune", ExportDir: "", Logger: quietLogger})
	if sw.defsPurgeEnabled() {
		t.Error("defsPurgeEnabled() = true for export+prune with empty ExportDir, want false")
	}
	res, err := sw.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Total != 0 || len(fs.deleteCalls) != 0 {
		t.Errorf("disabled sweep purged %d / %d delete calls, want 0/0", res.Total, len(fs.deleteCalls))
	}
}

// TestSweeper_ModeOffIsNoOp: the default off mode never touches the store.
func TestSweeper_ModeOffIsNoOp(t *testing.T) {
	fs := &fakeStore{purgeable: map[string][]store.RetiredDefRef{"agent": agentRefs("d1", "d2")}}
	sw := New(fs, Config{DefsMode: "", Logger: quietLogger}) // "" → off
	res, err := sw.sweepOnce(context.Background())
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Total != 0 || len(fs.deleteCalls) != 0 {
		t.Errorf("off-mode sweep purged %d / %d delete calls, want 0/0", res.Total, len(fs.deleteCalls))
	}
}

// TestSweeper_KeepLastNAndActiveExclusionHonored drives the whole stack against
// a REAL sqlite store: seed 5 versions, retire the 4 oldest, promote a retired
// one as active, then run the sweeper with keep_last_n=1. Only the retired,
// non-active, beyond-keep-N versions must be deleted.
func TestSweeper_KeepLastNAndActiveExclusionHonored(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	ids := []string{"v1", "v2", "v3", "v4", "v5"}
	for _, id := range ids {
		row := store.AgentDefRow{DefID: id, Name: "agent-x", Definition: json.RawMessage(`{"model":"x"}`)}
		if _, err := st.AgentDefCreate(ctx, row); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	for _, id := range ids[:4] { // retire v1..v4; v5 stays live
		if err := st.AgentDefSetRetired(ctx, id, true); err != nil {
			t.Fatalf("retire %s: %v", id, err)
		}
	}
	// Promote a retired version (v3) as active AFTER retiring, so the pointer
	// isn't cleared — the active guard must still exclude it.
	if err := st.AgentDefSetActive(ctx, "", "agent-x", "v3", "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote v3: %v", err)
	}

	// Now() in the future so the zero DefsMaxAge cutoff clears every row's age.
	sw := New(st, Config{
		DefsMode:      "prune",
		DefsKeepLastN: 1,
		Logger:        quietLogger,
		Now:           func() time.Time { return time.Now().Add(time.Hour) },
	})
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	// Purgeable: v1, v2 (v4 kept by keep-last-N=1, v3 active, v5 live).
	if res.Total != 2 || res.PerType["agent"] != 2 {
		t.Errorf("res = %+v, want total 2 / agent 2", res)
	}
	for _, id := range []string{"v1", "v2"} {
		if _, err := st.AgentDefGet(ctx, id); err == nil {
			t.Errorf("%s still present after sweep", id)
		}
	}
	for _, id := range []string{"v3", "v4", "v5"} {
		if _, err := st.AgentDefGet(ctx, id); err != nil {
			t.Errorf("%s wrongly deleted: %v", id, err)
		}
	}
}

// TestSweeper_DryRunCountsReportsPerType: the endpoint-backing preview counts
// purgeable versions per def-type without deleting.
func TestSweeper_DryRunCountsReportsPerType(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	ids := []string{"v1", "v2", "v3"}
	for _, id := range ids {
		if _, err := st.AgentDefCreate(ctx, store.AgentDefRow{DefID: id, Name: "agent-y", Definition: json.RawMessage(`{"model":"x"}`)}); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	for _, id := range ids { // retire all three
		if err := st.AgentDefSetRetired(ctx, id, true); err != nil {
			t.Fatalf("retire %s: %v", id, err)
		}
	}
	sw := New(st, Config{
		DefsMode:      "off", // counts are mode-independent
		DefsKeepLastN: 1,
		Logger:        quietLogger,
		Now:           func() time.Time { return time.Now().Add(time.Hour) },
	})
	counts, err := sw.DryRunCounts(ctx)
	if err != nil {
		t.Fatalf("DryRunCounts: %v", err)
	}
	// keep-last-N=1 keeps v3; v1, v2 purgeable.
	if counts["agent"] != 2 {
		t.Errorf("counts[agent] = %d, want 2", counts["agent"])
	}
	for _, dt := range []string{"skill", "webhook", "memory_backend"} {
		if counts[dt] != 0 {
			t.Errorf("counts[%s] = %d, want 0", dt, counts[dt])
		}
	}
	// No sessions seeded → the "chats" preview count is 0 (present regardless of
	// ChatsMode, mirroring the def-type counts).
	if counts["chats"] != 0 {
		t.Errorf("counts[chats] = %d, want 0", counts["chats"])
	}
}

// TestSweeper_HookDefsReportedExportedAndPruned: HookDefs were not on the
// sweeper's def-type list, so retired versions piled up forever and the
// GET /v1/_retention preview had no "hook" entry. Against a real sqlite store:
// the preview counts the retired version, export+prune writes it to disk then
// deletes it, and the active version survives.
func TestSweeper_HookDefsReportedExportedAndPruned(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	def := json.RawMessage(`{"event":"PreToolUse","match":{"tool":"Bash"},"body":{"code":"return {decision:'allow'}"}}`)
	for _, id := range []string{"h1", "h2"} {
		if _, err := st.HookDefCreate(ctx, store.HookDefRow{DefID: id, Name: "guard", Definition: def}); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	if err := st.HookDefSetRetired(ctx, "h1", true); err != nil {
		t.Fatalf("retire h1: %v", err)
	}
	if err := st.HookDefSetActive(ctx, "", "guard", "h2", "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote h2: %v", err)
	}

	dir := t.TempDir()
	sw := New(st, Config{
		DefsMode:  "export+prune",
		ExportDir: dir,
		Logger:    quietLogger,
		Now:       func() time.Time { return time.Now().Add(time.Hour) },
	})
	counts, err := sw.DryRunCounts(ctx)
	if err != nil {
		t.Fatalf("DryRunCounts: %v", err)
	}
	if n, ok := counts["hook"]; !ok || n != 1 {
		t.Errorf("counts[hook] = %d (present=%v), want 1", n, ok)
	}

	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.PerType["hook"] != 1 {
		t.Errorf("res.PerType[hook] = %d, want 1 (res=%+v)", res.PerType["hook"], res)
	}
	exports, _ := filepath.Glob(filepath.Join(dir, "*", "hook", "h1.json"))
	if len(exports) != 1 {
		t.Errorf("export files for h1 = %v, want one under <dir>/<day>/hook/", exports)
	}
	if _, err := st.HookDefGet(ctx, "h1"); err == nil {
		t.Error("retired h1 still present after sweep")
	}
	if _, err := st.HookDefGet(ctx, "h2"); err != nil {
		t.Errorf("active h2 wrongly deleted: %v", err)
	}
}

func boolPtr(b bool) *bool { return &b }

// seedCompletedChatSession creates a session with one completed run (with an
// event) — the aged-chat unit the chats sub-sweep prunes. Returns the session id.
func seedCompletedChatSession(t *testing.T, st teststore.Store, agentID string) string {
	t.Helper()
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, "t", "default", "")
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agentID})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, run.ID, "text", []byte(`{"t":"hi"}`)); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{Model: "m", Provider: "p"}, ""); err != nil {
		t.Fatal(err)
	}
	return sess.ID
}

// futureHour pins Now() an hour ahead so a just-completed session lands before
// the cutoff (Now()-ChatsMaxAge with the zero max-age used by these tests).
func futureHour() time.Time { return time.Now().Add(time.Hour) }

// seedChatSessionForAgent is seedCompletedChatSession with the SESSION's
// authoring agent under the caller's control. The chats split keys on
// sessions.agent — the same column #839's consolidation + History exclusions
// use — not on the run's agent_id, which seedCompletedChatSession varies while
// pinning every session to "default".
func seedChatSessionForAgent(t *testing.T, st teststore.Store, sessionAgent string) string {
	t.Helper()
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, "t", sessionAgent, "u1")
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: sessionAgent})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, run.ID, "text", []byte(`{"t":"hi"}`)); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{Model: "m", Provider: "p"}, ""); err != nil {
		t.Fatal(err)
	}
	return sess.ID
}

// internalChatsConfig is the shape every internal-chat test shares: the runtime's
// own maintenance agents age out after 3 days, real chats after 30. `at` pins
// Now() so a just-seeded session's age is whatever the test needs it to be.
func internalChatsConfig(at time.Time) Config {
	return Config{
		ChatsMode:           "prune",
		ChatsMaxAge:         30 * 24 * time.Hour,
		ChatsInternalMaxAge: 3 * 24 * time.Hour,
		InternalAgents:      []string{"memory/consolidator", "memory/extractor"},
		Logger:              quietLogger,
		Now:                 func() time.Time { return at },
	}
}

// TestSweeper_ChatsInternalAgentSessionPrunedAtShortAge: a session authored by an
// `internal:` agent is deleted once it passes the SHORT age, while a normal chat
// of the very same age is untouched because it is only 5 days into a 30-day
// retention. This is the whole feature — the consolidator's extractor children
// (13-18 per pass, forever) stop accumulating without shortening anyone's chats.
//
// The two counts are asserted separately: internal churn has to stay legible
// next to real chat retention rather than being summed into it.
func TestSweeper_ChatsInternalAgentSessionPrunedAtShortAge(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	internalID := seedChatSessionForAgent(t, st, "memory/extractor")
	normalID := seedChatSessionForAgent(t, st, "chat")

	// 5 days on: past the 3-day internal age, far short of the 30-day chat age.
	sw := New(st, internalChatsConfig(time.Now().Add(5*24*time.Hour)))
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.ChatsInternal != 1 {
		t.Errorf("res.ChatsInternal = %d, want 1", res.ChatsInternal)
	}
	if res.Chats != 0 {
		t.Errorf("res.Chats = %d, want 0 — a normal chat is 5 days into a 30-day retention", res.Chats)
	}
	if _, err := st.GetSession(ctx, internalID); err == nil {
		t.Errorf("internal session survived past its short age")
	}
	if _, err := st.GetSession(ctx, normalID); err != nil {
		t.Errorf("normal chat was pruned at the internal age: %v", err)
	}
}

// TestSweeper_ChatsNormalSessionPrunedAtGlobalAge is the regression guarding the
// pre-existing behaviour: a normal chat past the CONFIGURED chat age is still
// deleted exactly as before. The split adds an exclusion to that arm's query, so
// a botched exclusion (excluding everything, or inverting the sense) would leave
// real chats accumulating forever — silently, since nothing else would fail.
func TestSweeper_ChatsNormalSessionPrunedAtGlobalAge(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	normalID := seedChatSessionForAgent(t, st, "chat")

	// 40 days on: past the 30-day chat age.
	sw := New(st, internalChatsConfig(time.Now().Add(40*24*time.Hour)))
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Chats != 1 {
		t.Errorf("res.Chats = %d, want 1", res.Chats)
	}
	if _, err := st.GetSession(ctx, normalID); err == nil {
		t.Errorf("aged normal chat survived the global-age prune")
	}
}

// TestSweeper_ChatsInternalSessionYoungerThanShortAgeSurvives: the short age is
// an age, not a "delete internal chats" switch. A pass being diagnosed is hours
// old, and its transcripts have to still be there.
func TestSweeper_ChatsInternalSessionYoungerThanShortAgeSurvives(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	internalID := seedChatSessionForAgent(t, st, "memory/extractor")

	// 1 day on: inside the 3-day internal age.
	sw := New(st, internalChatsConfig(time.Now().Add(24*time.Hour)))
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.ChatsInternal != 0 {
		t.Errorf("res.ChatsInternal = %d, want 0 — the session is 1 day old against a 3-day age", res.ChatsInternal)
	}
	if _, err := st.GetSession(ctx, internalID); err != nil {
		t.Errorf("internal session younger than the short age was deleted: %v", err)
	}
}

// TestSweeper_ChatsPinnedInternalSessionSurvivesAnyAge: pinning is the documented
// escape hatch. An operator investigating a bad consolidation pass pins the
// extractor chat and it survives regardless of age — which is why no second
// per-chat override exists.
func TestSweeper_ChatsPinnedInternalSessionSurvivesAnyAge(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	pinnedID := seedChatSessionForAgent(t, st, "memory/extractor")
	unpinnedID := seedChatSessionForAgent(t, st, "memory/extractor")
	if err := st.SetSessionMeta(ctx, pinnedID, store.SessionMetaPatch{Pinned: boolPtr(true)}); err != nil {
		t.Fatalf("pin: %v", err)
	}

	// A year on — far past every cutoff in play.
	sw := New(st, internalChatsConfig(time.Now().Add(365*24*time.Hour)))
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.ChatsInternal != 1 {
		t.Errorf("res.ChatsInternal = %d, want 1 (only the unpinned one)", res.ChatsInternal)
	}
	if _, err := st.GetSession(ctx, pinnedID); err != nil {
		t.Errorf("PINNED internal session was deleted; pinning must exempt it from every retention path: %v", err)
	}
	if _, err := st.GetSession(ctx, unpinnedID); err == nil {
		t.Errorf("unpinned internal session survived")
	}
}

// TestSweeper_ChatsInternalSessionNeverExported: under export+prune a normal chat
// is archived before deletion, but an internal chat is deleted outright. Writing
// ~15 extractor bundles per consolidation pass is volume for content whose only
// value was short-term debugging.
func TestSweeper_ChatsInternalSessionNeverExported(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	dir := t.TempDir()
	internalID := seedChatSessionForAgent(t, st, "memory/extractor")
	normalID := seedChatSessionForAgent(t, st, "chat")

	// 40 days on: both are past their respective cutoffs.
	cfg := internalChatsConfig(time.Now().Add(40 * 24 * time.Hour))
	cfg.ChatsMode = "export+prune"
	cfg.ExportDir = dir
	sw := New(st, cfg)
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Chats != 1 || res.ChatsInternal != 1 {
		t.Fatalf("res.Chats = %d / res.ChatsInternal = %d, want 1 / 1", res.Chats, res.ChatsInternal)
	}
	// The normal chat's bundle is on disk.
	if m, _ := filepath.Glob(filepath.Join(dir, "chats", "*", normalID+".json")); len(m) != 1 {
		t.Errorf("normal chat bundle = %v, want one chats/<day>/%s.json", m, normalID)
	}
	// The internal chat's is NOT — anywhere under the export dir.
	if m, _ := filepath.Glob(filepath.Join(dir, "chats", "*", internalID+".json")); len(m) != 0 {
		t.Errorf("internal chat was exported to %v; internal chats are deleted outright", m)
	}
	// Both are gone from the store — skipping the export must not skip the delete.
	if _, err := st.GetSession(ctx, internalID); err == nil {
		t.Errorf("internal session survived the delete-only prune")
	}
	if _, err := st.GetSession(ctx, normalID); err == nil {
		t.Errorf("normal session survived export+prune")
	}
}

// TestSweeper_ChatsInternalZeroAgeInheritsGlobalAge: a configured 0 means
// "inherit the global chat age" — the opt-out for an operator who wants one age
// across the board — and emphatically NOT "delete immediately". Reading 0 as
// no-minimum-age (which is what it means on every sibling *MaxAge knob) would
// delete every internal chat on the first tick.
func TestSweeper_ChatsInternalZeroAgeInheritsGlobalAge(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	internalID := seedChatSessionForAgent(t, st, "memory/extractor")

	// 5 days on, internal age unset: inheriting the 30-day chat age keeps it.
	cfg := internalChatsConfig(time.Now().Add(5 * 24 * time.Hour))
	cfg.ChatsInternalMaxAge = 0
	sw := New(st, cfg)
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.ChatsInternal != 0 {
		t.Errorf("res.ChatsInternal = %d, want 0 — 0 inherits the 30-day chat age, it does not mean delete now", res.ChatsInternal)
	}
	if _, err := st.GetSession(ctx, internalID); err != nil {
		t.Errorf("internal session deleted under an inherited 30-day age at 5 days: %v", err)
	}

	// Past the inherited age it does go, on the internal arm.
	cfg = internalChatsConfig(time.Now().Add(40 * 24 * time.Hour))
	cfg.ChatsInternalMaxAge = 0
	if res, err = New(st, cfg).sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce (past inherited age): %v", err)
	}
	if res.ChatsInternal != 1 {
		t.Errorf("res.ChatsInternal = %d, want 1 once past the inherited age", res.ChatsInternal)
	}
}

// TestSweeper_ChatsDryRunCountsSplitByInternal: the read-only preview behind
// GET /v1/_retention splits the same way the sweep does. A preview that counted
// every aged chat under one key would misreport which cutoff applies to what,
// and both keys are always present so the report shape is stable.
func TestSweeper_ChatsDryRunCountsSplitByInternal(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	seedChatSessionForAgent(t, st, "memory/extractor")
	seedChatSessionForAgent(t, st, "memory/consolidator")
	seedChatSessionForAgent(t, st, "chat")

	// 5 days on: both internal chats are eligible, the normal one is not.
	counts, err := New(st, internalChatsConfig(time.Now().Add(5*24*time.Hour))).DryRunCounts(ctx)
	if err != nil {
		t.Fatalf("DryRunCounts: %v", err)
	}
	if counts["chats_internal"] != 2 {
		t.Errorf("counts[chats_internal] = %d, want 2", counts["chats_internal"])
	}
	if counts["chats"] != 0 {
		t.Errorf("counts[chats] = %d, want 0 — the normal chat is inside its 30-day age, and internal chats must not be counted here", counts["chats"])
	}

	// 40 days on, every session past every cutoff: this is the case that proves
	// "chats" actually EXCLUDES the internal ones. At 5 days above, an unfiltered
	// "chats" query would also have returned 0 (nothing was 30 days old yet), so
	// that assertion alone never exercised the exclusion.
	counts, err = New(st, internalChatsConfig(time.Now().Add(40*24*time.Hour))).DryRunCounts(ctx)
	if err != nil {
		t.Fatalf("DryRunCounts (all aged): %v", err)
	}
	if counts["chats"] != 1 {
		t.Errorf("counts[chats] = %d, want 1 — the two internal chats belong to chats_internal, not here", counts["chats"])
	}
	if counts["chats_internal"] != 2 {
		t.Errorf("counts[chats_internal] = %d, want 2", counts["chats_internal"])
	}

	// With no agent declared internal the split is off: everything is a chat, and
	// the key is still present (reporting 0) so the shape does not shift.
	plain := internalChatsConfig(time.Now().Add(40 * 24 * time.Hour))
	plain.InternalAgents = nil
	counts, err = New(st, plain).DryRunCounts(ctx)
	if err != nil {
		t.Fatalf("DryRunCounts (no internal agents): %v", err)
	}
	if counts["chats"] != 3 {
		t.Errorf("counts[chats] = %d, want 3 with no internal agents declared", counts["chats"])
	}
	if n, ok := counts["chats_internal"]; !ok || n != 0 {
		t.Errorf("counts[chats_internal] = %d (present=%v), want 0 and present", n, ok)
	}
}

// TestSweeper_ChatsPinnedSessionNotPruned: the chats sub-sweep never deletes a
// PINNED session (the store excludes it), while an identical unpinned aged
// session IS pruned. Drives the whole stack against a real sqlite store.
func TestSweeper_ChatsPinnedSessionNotPruned(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	pinnedID := seedCompletedChatSession(t, st, "pinned-a")
	unpinnedID := seedCompletedChatSession(t, st, "unpinned-a")
	if err := st.SetSessionMeta(ctx, pinnedID, store.SessionMetaPatch{Pinned: boolPtr(true)}); err != nil {
		t.Fatalf("pin: %v", err)
	}

	sw := New(st, Config{ChatsMode: "prune", Logger: quietLogger, Now: futureHour})
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Chats != 1 {
		t.Errorf("res.Chats = %d, want 1 (only the unpinned session)", res.Chats)
	}
	if _, err := st.GetSession(ctx, pinnedID); err != nil {
		t.Errorf("pinned session was pruned: %v", err)
	}
	if _, err := st.GetSession(ctx, unpinnedID); err == nil {
		t.Errorf("unpinned aged session survived the prune")
	}
}

// TestSweeper_ChatsDryRunDeletesNothing: DryRun counts the aged session but never
// cascade-deletes it.
func TestSweeper_ChatsDryRunDeletesNothing(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	sid := seedCompletedChatSession(t, st, "dry-a")
	sw := New(st, Config{ChatsMode: "prune", DryRun: true, Logger: quietLogger, Now: futureHour})
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Chats != 1 {
		t.Errorf("res.Chats = %d, want 1 (counts what WOULD be pruned)", res.Chats)
	}
	if _, err := st.GetSession(ctx, sid); err != nil {
		t.Errorf("dry-run deleted the session: %v", err)
	}
}

// TestSweeper_ChatsExportPruneWritesBundleThenDeletes: each aged session is
// written to <ExportDir>/chats/<day>/<sid>.json (with its runs, events,
// interrupts and evaluations) before it is deleted with them.
func TestSweeper_ChatsExportPruneWritesBundleThenDeletes(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	dir := t.TempDir()
	sid := seedCompletedChatSession(t, st, "exp-a")
	runs, err := st.RunsForSession(ctx, sid)
	if err != nil || len(runs) == 0 {
		t.Fatalf("RunsForSession = %d runs, %v", len(runs), err)
	}
	if _, err := st.InterruptCreate(ctx, store.InterruptRow{InterruptID: store.MintInterruptID(time.Now()), RunID: runs[0].ID,
		Question: "canary question", Priority: store.InterruptPriorityNormal, CreatedAt: time.Now()}); err != nil {
		t.Fatalf("InterruptCreate: %v", err)
	}
	if _, err := st.EvaluationSubmit(ctx, store.EvaluationRow{EvalID: "ev_exp", RunID: runs[0].ID, Score: 0.5,
		EmitterRole: "external", Rationale: "canary rationale"}); err != nil {
		t.Fatalf("EvaluationSubmit: %v", err)
	}
	sw := New(st, Config{ChatsMode: "export+prune", ExportDir: dir, Logger: quietLogger, Now: futureHour})
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Chats != 1 {
		t.Errorf("res.Chats = %d, want 1", res.Chats)
	}
	// Bundle written under <dir>/chats/<day>/<sid>.json.
	matches, _ := filepath.Glob(filepath.Join(dir, "chats", "*", sid+".json"))
	if len(matches) != 1 {
		t.Fatalf("export glob = %v, want one chats/<day>/%s.json", matches, sid)
	}
	blob, err := os.ReadFile(matches[0])
	if err != nil ||
		!bytes.Contains(blob, []byte(sid)) ||
		!bytes.Contains(blob, []byte(`"runs"`)) ||
		!bytes.Contains(blob, []byte(`"events"`)) {
		t.Errorf("bundle missing session_id / runs / events: err=%v", err)
	}
	if !bytes.Contains(blob, []byte("canary question")) || !bytes.Contains(blob, []byte("canary rationale")) {
		t.Errorf("bundle misses the run's interrupt or evaluation, which the delete takes:\n%s", blob)
	}
	// Deletion followed the export.
	if _, err := st.GetSession(ctx, sid); err == nil {
		t.Errorf("session survived export+prune")
	}
	if ints, err := st.InterruptListByRun(ctx, runs[0].ID, ""); err != nil || len(ints) != 0 {
		t.Errorf("retention left %d interrupts, %v; want 0", len(ints), err)
	}
	if _, err := st.EvaluationGet(ctx, "ev_exp"); err == nil {
		t.Errorf("the run's evaluation outlived it")
	}
}

// TestSweeper_ChatsExportPruneWithoutExportDirDisabled: export+prune with no
// ExportDir is a no-op (never delete a session we can't export).
func TestSweeper_ChatsExportPruneWithoutExportDirDisabled(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	sid := seedCompletedChatSession(t, st, "noexp-a")
	sw := New(st, Config{ChatsMode: "export+prune", Logger: quietLogger, Now: futureHour}) // no ExportDir
	if sw.chatsPruneEnabled() {
		t.Error("chatsPruneEnabled() = true for export+prune with empty ExportDir, want false")
	}
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Chats != 0 {
		t.Errorf("disabled chats sweep pruned %d, want 0", res.Chats)
	}
	if _, err := st.GetSession(ctx, sid); err != nil {
		t.Errorf("disabled sweep deleted the session: %v", err)
	}
}

// ---- RFC BM Phase 3: retired-agent memory reclamation ----

func newTestSqlMem(t *testing.T) *sqlmem.Manager {
	t.Helper()
	m, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// seedRetiredAgent creates n versions of (tenant, name) and retires all of them
// (LiveVersionCount == 0). seedLiveAgent leaves the version live.
func seedRetiredAgent(t *testing.T, st teststore.Store, tenant, name string, n int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		id := tenant + "-" + name + "-v" + string(rune('1'+i))
		row := store.AgentDefRow{DefID: id, Name: name, TenantID: tenant, Definition: json.RawMessage(`{"model":"x"}`)}
		if _, err := st.AgentDefCreate(ctx, row); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		if err := st.AgentDefSetRetired(ctx, id, true); err != nil {
			t.Fatalf("retire %s: %v", id, err)
		}
	}
}

func seedLiveAgent(t *testing.T, st teststore.Store, tenant, name string) {
	t.Helper()
	id := tenant + "-" + name + "-live"
	row := store.AgentDefRow{DefID: id, Name: name, TenantID: tenant, Definition: json.RawMessage(`{"model":"x"}`)}
	if _, err := st.AgentDefCreate(context.Background(), row); err != nil {
		t.Fatalf("create live %s: %v", id, err)
	}
}

// seedAgentSQLScope provisions the (tenant, agent, name) SQL-Memory scope with a
// table so ListScopes reports it and DropScope has something to drop.
func seedAgentSQLScope(t *testing.T, sm *sqlmem.Manager, tenant, name string) {
	t.Helper()
	key := sqlmem.ScopeKey{Tenant: tenant, Scope: "agent", ScopeID: name}
	if _, err := sm.Exec(context.Background(), key, `CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`, nil, 0); err != nil {
		t.Fatalf("seed sql scope %s/%s: %v", tenant, name, err)
	}
	if _, err := sm.Exec(context.Background(), key, `INSERT INTO t (v) VALUES ('x')`, nil, 0); err != nil {
		t.Fatalf("seed sql row %s/%s: %v", tenant, name, err)
	}
}

func seedAgentDirent(t *testing.T, st teststore.Store, tenant, name string) {
	t.Helper()
	_, err := st.DirentCreate(context.Background(), store.DirentRow{
		TenantID: tenant, Scope: "agent", ScopeID: name,
		ParentPath: "/", Name: "doc1", Kind: "document", ResourceRef: json.RawMessage(`{"document_id":"doc-1"}`),
	})
	if err != nil {
		t.Fatalf("seed dirent %s/%s: %v", tenant, name, err)
	}
}

func direntCount(t *testing.T, st teststore.Store, tenant, name string) int {
	t.Helper()
	rows, err := st.DirentListUnder(context.Background(), tenant, "agent", name, "/")
	if err != nil {
		t.Fatalf("dirent list %s/%s: %v", tenant, name, err)
	}
	return len(rows)
}

func sqlScopeExists(t *testing.T, sm *sqlmem.Manager, tenant, name string) bool {
	t.Helper()
	scopes, err := sm.ListScopes(context.Background())
	if err != nil {
		t.Fatalf("list scopes: %v", err)
	}
	for _, k := range scopes {
		if k.Tenant == tenant && k.Scope == "agent" && k.ScopeID == name {
			return true
		}
	}
	return false
}

func memKeyCount(t *testing.T, st teststore.Store, name string) int {
	t.Helper()
	entries, _, err := st.MemoryList(context.Background(), "", store.MemoryScopeAgent, name, "", 1000)
	if err != nil {
		t.Fatalf("memory list %q: %v", name, err)
	}
	return len(entries)
}

// TestSweeper_MemReclaimsRetiredAgent: a fully-retired + old agent's SQL-Memory
// scope, dirents, and base-memory k/v are all reclaimed; a live agent's are not.
func TestSweeper_MemReclaimsRetiredAgent(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()
	sm := newTestSqlMem(t)

	// Dead agent (all versions retired) in tenant "acme".
	seedRetiredAgent(t, st, "acme", "dead", 2)
	seedAgentSQLScope(t, sm, "acme", "dead")
	seedAgentDirent(t, st, "acme", "dead")
	if err := st.MemorySet(ctx, "", store.MemoryScopeAgent, "dead", "k1", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}
	// Live agent — must be untouched.
	seedLiveAgent(t, st, "acme", "alive")
	seedAgentSQLScope(t, sm, "acme", "alive")
	seedAgentDirent(t, st, "acme", "alive")
	if err := st.MemorySet(ctx, "", store.MemoryScopeAgent, "alive", "k1", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}

	sw := New(st, Config{MemMode: "prune", SQLMem: sm, Logger: quietLogger, Now: futureHour})
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	// One (tenant,name) scope reclamation + one globally-dead base-memory drop = 2.
	if res.Mem != 2 {
		t.Errorf("res.Mem = %d, want 2", res.Mem)
	}
	if sqlScopeExists(t, sm, "acme", "dead") {
		t.Error("dead agent's SQL-Memory scope survived")
	}
	if n := direntCount(t, st, "acme", "dead"); n != 0 {
		t.Errorf("dead agent dirents = %d, want 0", n)
	}
	if n := memKeyCount(t, st, "dead"); n != 0 {
		t.Errorf("dead agent base memory keys = %d, want 0", n)
	}
	// Live agent fully intact.
	if !sqlScopeExists(t, sm, "acme", "alive") {
		t.Error("live agent's SQL-Memory scope was dropped")
	}
	if n := direntCount(t, st, "acme", "alive"); n != 1 {
		t.Errorf("live agent dirents = %d, want 1", n)
	}
	if n := memKeyCount(t, st, "alive"); n != 1 {
		t.Errorf("live agent base memory keys = %d, want 1", n)
	}
}

// TestSweeper_MemBaseMemoryOnlyDroppedWhenGloballyDead is the cross-tenant safety
// test: a name retired in tenant A but LIVE in tenant B keeps its base memory
// (scope_id is the bare name, shared across tenants), while tenant A's
// tenant-qualified SQL-Memory scope + dirents are still reclaimed and tenant B's
// are untouched.
func TestSweeper_MemBaseMemoryOnlyDroppedWhenGloballyDead(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()
	sm := newTestSqlMem(t)

	// "shared" is retired in tenant A, LIVE in tenant B → NOT globally dead.
	seedRetiredAgent(t, st, "A", "shared", 1)
	seedLiveAgent(t, st, "B", "shared")
	seedAgentSQLScope(t, sm, "A", "shared")
	seedAgentSQLScope(t, sm, "B", "shared")
	seedAgentDirent(t, st, "A", "shared")
	seedAgentDirent(t, st, "B", "shared")
	// Base memory is keyed by the bare name — a single partition both share.
	if err := st.MemorySet(ctx, "", store.MemoryScopeAgent, "shared", "k1", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}

	sw := New(st, Config{MemMode: "prune", SQLMem: sm, Logger: quietLogger, Now: futureHour})
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	// Only tenant A's scope reclaimed (1 unit); base memory NOT dropped.
	if res.Mem != 1 {
		t.Errorf("res.Mem = %d, want 1 (tenant A scope only)", res.Mem)
	}
	if n := memKeyCount(t, st, "shared"); n != 1 {
		t.Errorf("shared base memory keys = %d, want 1 (a live tenant still uses it)", n)
	}
	if sqlScopeExists(t, sm, "A", "shared") {
		t.Error("tenant A's retired SQL-Memory scope survived")
	}
	if !sqlScopeExists(t, sm, "B", "shared") {
		t.Error("tenant B's LIVE SQL-Memory scope was wrongly dropped")
	}
	if n := direntCount(t, st, "A", "shared"); n != 0 {
		t.Errorf("tenant A dirents = %d, want 0", n)
	}
	if n := direntCount(t, st, "B", "shared"); n != 1 {
		t.Errorf("tenant B dirents = %d, want 1 (live, untouched)", n)
	}
}

// TestSweeper_MemExportThenDelete: export+prune writes the scope dump, dirents,
// and base-memory bundles before deleting.
func TestSweeper_MemExportThenDelete(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()
	sm := newTestSqlMem(t)

	seedRetiredAgent(t, st, "acme", "dead", 1)
	seedAgentSQLScope(t, sm, "acme", "dead")
	seedAgentDirent(t, st, "acme", "dead")
	if err := st.MemorySet(ctx, "", store.MemoryScopeAgent, "dead", "k1", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}

	sw := New(st, Config{MemMode: "export+prune", ExportDir: dir, SQLMem: sm, Logger: quietLogger, Now: futureHour})
	if _, err := sw.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}

	// Each facet wrote at least one JSON file under agents/<day>/<kind>/.
	for _, kind := range []string{"sqlmem", "dirents", "agent-memory"} {
		var found int
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
			if d != nil && !d.IsDir() && filepath.Base(filepath.Dir(p)) == kind {
				found++
			}
			return nil
		})
		if found == 0 {
			t.Errorf("export kind %q wrote no file under %s", kind, dir)
		}
	}
	// And the data is actually gone.
	if sqlScopeExists(t, sm, "acme", "dead") {
		t.Error("scope survived export+prune")
	}
	if memKeyCount(t, st, "dead") != 0 {
		t.Error("base memory survived export+prune")
	}
}

// readMemExport returns the one export file of kind whose name starts with
// prefix, by the glob an operator would use.
func readMemExport(t *testing.T, dir, kind, prefix string) []byte {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "agents", futureHour().UTC().Format("2006-01-02"), kind, prefix+"__*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("%s exports named %s__*.json: %v (%v), want one", kind, prefix, files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Each agent reclaimed in one pass has an export of its own, also where the
// names read the same once made safe for a file name: one file for two of them
// would keep the second and lose the first, whose data is deleted all the same.
func TestSweeper_MemExportsOfCollidingNamesAreSeparateFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	agents := [][2]string{
		{"acme", "team/a"}, {"acme", "team_a"}, // the sanitized '/'
		{"b", "c__d"}, {"b__c", "d"}, // the separator inside a tenant or a name
	}
	for _, a := range agents {
		seedRetiredAgent(t, st, a[0], a[1], 1)
		seedAgentDirent(t, st, a[0], a[1])
	}
	sw := New(st, Config{MemMode: "export+prune", ExportDir: dir, Logger: quietLogger, Now: futureHour})
	if _, err := sw.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}

	files, err := filepath.Glob(filepath.Join(dir, "agents", "*", "dirents", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	exported := map[[2]string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var rows []store.DirentRow
		if err := json.Unmarshal(b, &rows); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, r := range rows {
			exported[[2]string{r.TenantID, r.ScopeID}] = true
		}
	}
	for _, a := range agents {
		if n := direntCount(t, st, a[0], a[1]); n != 0 {
			t.Errorf("%v: %d names left, want the agent reclaimed", a, n)
		}
		if !exported[a] {
			t.Errorf("%v: its names were deleted and no export has them (files %v)", a, files)
		}
	}
}

// A tenant and name too long for a file name still export, or the agent would
// never be reclaimed; two that read the same once cut keep a file each.
func TestSweeper_MemExportsOfLongNamesFitAFileName(t *testing.T) {
	dir := t.TempDir()
	sw := New(nil, Config{ExportDir: dir, Logger: quietLogger, Now: futureHour})
	// Odd and even offsets, so one of them puts the cut inside a two-byte character.
	for _, tenant := range []string{strings.Repeat("é", 200), "a" + strings.Repeat("é", 200)} {
		for _, name := range []string{"one", "two"} {
			if err := sw.writeMemExport("dirents", tenant, name, tenant+name); err != nil {
				t.Fatalf("export: %v", err)
			}
		}
	}
	// 240 bytes: it fitted before the hash was part of the name.
	if err := sw.writeMemExport("dirents", strings.Repeat("t", 110), strings.Repeat("n", 128), "fits"); err != nil {
		t.Fatalf("export: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "agents", "*", "dirents", "*.json"))
	if err != nil || len(files) != 5 {
		t.Fatalf("%d files (%v), want one per export", len(files), err)
	}
	for _, f := range files {
		if base := filepath.Base(f); len(base) > 255 || !utf8.ValidString(base) {
			t.Errorf("file name of %d bytes, valid UTF-8 %v: %q", len(base), utf8.ValidString(base), base)
		}
	}
}

// errSQLMem is a fake SQLMemory whose ExportScope fails, to prove export-then-
// delete never drops a scope it couldn't export.
type errSQLMem struct {
	scopes  []sqlmem.ScopeKey
	dropped []sqlmem.ScopeKey
}

func (e *errSQLMem) ListScopes(context.Context) ([]sqlmem.ScopeKey, error) { return e.scopes, nil }
func (e *errSQLMem) ListTenantScopes(_ context.Context, tenant string) ([]sqlmem.ScopeKey, error) {
	return tenantScopes(e.scopes, tenant), nil
}
func (e *errSQLMem) PlaneExists(context.Context, sqlmem.ScopeKey) (bool, error) { return true, nil }
func (e *errSQLMem) Exec(context.Context, sqlmem.ScopeKey, string, []any, int) (*sqlmem.ExecResult, error) {
	return &sqlmem.ExecResult{}, nil
}
func (e *errSQLMem) ExportScope(context.Context, sqlmem.ScopeKey) (*sqlmem.ScopeDump, error) {
	return nil, errExportBoom
}
func (e *errSQLMem) DropScope(_ context.Context, k sqlmem.ScopeKey) (bool, error) {
	e.dropped = append(e.dropped, k)
	return true, nil
}

var errExportBoom = &boomErr{}

type boomErr struct{}

func (*boomErr) Error() string { return "boom" }

// TestSweeper_MemExportFailureSkipsDrop: an export failure on the SQL-Memory
// scope skips BOTH the scope drop and the dirent delete for that agent.
func TestSweeper_MemExportFailureSkipsDrop(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	seedRetiredAgent(t, st, "acme", "dead", 1)
	seedAgentDirent(t, st, "acme", "dead")

	fake := &errSQLMem{scopes: []sqlmem.ScopeKey{{Tenant: "acme", Scope: "agent", ScopeID: "dead"}}}
	sw := New(st, Config{MemMode: "export+prune", ExportDir: t.TempDir(), SQLMem: fake, Logger: quietLogger, Now: futureHour})
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Mem != 0 {
		t.Errorf("res.Mem = %d, want 0 (export failed → nothing reclaimed)", res.Mem)
	}
	if len(fake.dropped) != 0 {
		t.Errorf("DropScope called %d time(s) despite export failure", len(fake.dropped))
	}
	if n := direntCount(t, st, "acme", "dead"); n != 1 {
		t.Errorf("dirents = %d, want 1 (dirent delete must be skipped when the scope export failed)", n)
	}
}

// TestSweeper_MemDryRunCounts: the report preview counts reclaimable agents
// without deleting anything.
func TestSweeper_MemDryRunCounts(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()
	sm := newTestSqlMem(t)

	seedRetiredAgent(t, st, "acme", "dead", 1)
	seedAgentSQLScope(t, sm, "acme", "dead")
	if err := st.MemorySet(ctx, "", store.MemoryScopeAgent, "dead", "k1", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}
	seedLiveAgent(t, st, "acme", "alive")
	seedAgentSQLScope(t, sm, "acme", "alive")

	sw := New(st, Config{MemMode: "off", SQLMem: sm, Logger: quietLogger, Now: futureHour})
	counts, err := sw.DryRunCounts(ctx)
	if err != nil {
		t.Fatalf("DryRunCounts: %v", err)
	}
	// dead: 1 tenant scope + 1 globally-dead base memory = 2; alive not counted.
	if counts["mem"] != 2 {
		t.Errorf("counts[mem] = %d, want 2", counts["mem"])
	}
	// Nothing deleted by the preview.
	if !sqlScopeExists(t, sm, "acme", "dead") {
		t.Error("DryRunCounts dropped the scope")
	}
	if memKeyCount(t, st, "dead") != 1 {
		t.Error("DryRunCounts deleted base memory")
	}
}

// TestSweeper_MemBaseMemoryReclaimedBeyondScopeIDsCap is a regression for the
// review's finding #1: pass 2 must NOT gate on MemoryListScopeIDs (capped at the
// 200 most-recently-updated scopes). A retired agent's base memory is stale, so
// it sorts out of that window in a busy deployment; if pass 2 gated on the cap it
// would never reclaim it. Here the retired agent's memory is seeded FIRST (oldest
// updated_at) and then 200 fresher scopes are added, pushing the retired agent to
// rank 201 — outside the cap. The reclaim must still happen.
func TestSweeper_MemBaseMemoryReclaimedBeyondScopeIDsCap(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	// The retired agent, with the OLDEST base-memory row.
	seedRetiredAgent(t, st, "acme", "dead", 1)
	if err := st.MemorySet(ctx, "", store.MemoryScopeAgent, "dead", "k1", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}
	// 200 fresher agent-memory scopes (no defs — they exist only to fill the
	// MemoryListScopeIDs top-200 window and evict "dead" from it).
	for i := 0; i < 200; i++ {
		id := "live-" + strconv.Itoa(i)
		if err := st.MemorySet(ctx, "", store.MemoryScopeAgent, id, "k", json.RawMessage(`1`), 0); err != nil {
			t.Fatal(err)
		}
	}
	// Sanity: "dead" is NOT in the (capped) MemoryListScopeIDs window.
	ids, err := st.MemoryListScopeIDs(ctx, "", store.MemoryScopeAgent)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range ids {
		if s.ScopeID == "dead" {
			t.Fatalf("test precondition broken: 'dead' is inside the %d-row cap; can't prove the bug", len(ids))
		}
	}

	sw := New(st, Config{MemMode: "prune", Logger: quietLogger, Now: futureHour})
	if _, err := sw.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if n := memKeyCount(t, st, "dead"); n != 0 {
		t.Errorf("retired agent base memory NOT reclaimed (keys=%d) — pass 2 skipped it because it fell outside the MemoryListScopeIDs cap", n)
	}
}

// TestSweeper_MemRunsBeforeDefsPurge is a regression for the review's finding #2:
// with keep_last_n=0 the defs purge and the mem reclaim run in the same tick, and
// the mem sweep keys off AgentDefListNames — so it MUST run before the defs purge,
// or the purge removes the agent's last def version first and the mem sweep can no
// longer find it, orphaning its base memory forever.
func TestSweeper_MemRunsBeforeDefsPurge(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	seedRetiredAgent(t, st, "acme", "dead", 1) // 1 retired, non-active, old version
	if err := st.MemorySet(ctx, "", store.MemoryScopeAgent, "dead", "k1", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}

	// Defs purge (keep_last_n=0 → purges the sole retired version) AND mem reclaim
	// both enabled in the same sweep.
	sw := New(st, Config{
		DefsMode: "prune", DefsKeepLastN: 0,
		MemMode: "prune",
		Logger:  quietLogger, Now: futureHour,
	})
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	// The def version is purged AND the base memory is reclaimed (mem ran first).
	if res.Total != 1 {
		t.Errorf("res.Total = %d, want 1 (the retired def version purged)", res.Total)
	}
	if n := memKeyCount(t, st, "dead"); n != 0 {
		t.Errorf("base memory NOT reclaimed (keys=%d) — the defs purge removed the agent before the mem sweep saw it", n)
	}
}

// memKeyCountTenant counts base-memory keys under (tenant, scope=agent, name) —
// the per-tenant variant of memKeyCount (which reads only the "" partition).
func memKeyCountTenant(t *testing.T, st teststore.Store, tenant, name string) int {
	t.Helper()
	entries, _, err := st.MemoryList(context.Background(), tenant, store.MemoryScopeAgent, name, "", 1000)
	if err != nil {
		t.Fatalf("memory list %s/%q: %v", tenant, name, err)
	}
	return len(entries)
}

// TestRetentionSweep_PerTenantFanout is the RFC BL fan-out regression: a
// globally-dead agent whose base memory spans TWO tenant partitions is reclaimed
// in BOTH, while a live agent's memory survives. Fails on the pre-fan-out code,
// whose single MemoryDeleteScope(ctx, "", ...) touched only the "" partition and
// stranded tenants A and B.
func TestRetentionSweep_PerTenantFanout(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	// "dead" is globally dead: retired in BOTH tenant A and tenant B, live nowhere.
	seedRetiredAgent(t, st, "A", "dead", 1)
	seedRetiredAgent(t, st, "B", "dead", 1)
	// Its base memory exists in each tenant's own partition (post-RFC-BL).
	if err := st.MemorySet(ctx, "A", store.MemoryScopeAgent, "dead", "k1", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}
	if err := st.MemorySet(ctx, "B", store.MemoryScopeAgent, "dead", "k1", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}
	// A live agent in tenant A with its own memory — must survive untouched.
	seedLiveAgent(t, st, "A", "alive")
	if err := st.MemorySet(ctx, "A", store.MemoryScopeAgent, "alive", "k1", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}

	sw := New(st, Config{MemMode: "prune", Logger: quietLogger, Now: futureHour})
	if _, err := sw.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}

	// BOTH tenant partitions of the dead agent's base memory are reclaimed.
	if n := memKeyCountTenant(t, st, "A", "dead"); n != 0 {
		t.Errorf("tenant A dead-agent memory = %d, want 0 (fan-out must reclaim it)", n)
	}
	if n := memKeyCountTenant(t, st, "B", "dead"); n != 0 {
		t.Errorf("tenant B dead-agent memory = %d, want 0 (fan-out must reclaim it)", n)
	}
	// The live agent's memory is intact.
	if n := memKeyCountTenant(t, st, "A", "alive"); n != 1 {
		t.Errorf("live agent memory = %d, want 1 (must not be reclaimed)", n)
	}
}

// A no-trace chat is deleted at its age like any other and never exported:
// "not retained" means no copy is made of it, markers included.
func TestSweeper_ANoTraceChatIsDeletedAndNeverExported(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()

	dir := t.TempDir()
	normalID := seedCompletedChatSession(t, st, "exp-plain")
	sess, err := st.CreateSession(ctx, "t", "default", "")
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "exp-quiet", Retention: retentionmode.None})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}

	sw := New(st, Config{ChatsMode: "export+prune", ExportDir: dir, Logger: quietLogger, Now: futureHour})
	res, err := sw.sweepOnce(ctx)
	if err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if res.Chats != 2 {
		t.Errorf("res.Chats = %d, want 2: both chats are past their age", res.Chats)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "chats", "*", normalID+".json")); len(m) != 1 {
		t.Errorf("ordinary chat bundle = %v, want one", m)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "chats", "*", sess.ID+".json")); len(m) != 0 {
		t.Errorf("a no-trace chat was exported to %v", m)
	}
	var nf *store.ErrNotFound
	if _, err := st.GetSession(ctx, sess.ID); !errors.As(err, &nf) {
		t.Errorf("the no-trace chat was not deleted: err = %v", err)
	}
}

// The delete takes every interrupt, evaluation and queue row, so the export has
// to hold every one of them: also past the 200 rows an interrupt list returns,
// past the 100 an evaluation list defaults to, and past one export page.
func TestSweeper_ChatsExportHoldsEveryRowTheDeleteTakes(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()
	dir := t.TempDir()
	sid := seedCompletedChatSession(t, st, "exp-all")
	runs, err := st.RunsForSession(ctx, sid)
	if err != nil || len(runs) == 0 {
		t.Fatalf("RunsForSession = %d runs, %v", len(runs), err)
	}
	runID := runs[0].ID
	const n = exportPageSize + 1
	at := time.Now()
	for i := 0; i < n; i++ {
		if _, err := st.InterruptCreate(ctx, store.InterruptRow{InterruptID: fmt.Sprintf("intr_%04d", i), RunID: runID,
			Question: "q", Priority: store.InterruptPriorityNormal, CreatedAt: at}); err != nil {
			t.Fatalf("InterruptCreate: %v", err)
		}
		if _, err := st.EvaluationSubmit(ctx, store.EvaluationRow{EvalID: fmt.Sprintf("ev_%04d", i), RunID: runID, Score: 1,
			EmitterRole: "external"}); err != nil {
			t.Fatalf("EvaluationSubmit: %v", err)
		}
	}
	// One row that names the run, one that names only the session.
	for id, src := range map[string]string{"mp_run": runID, "mp_session": ""} {
		if err := st.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{ID: id, TenantID: "t", Scope: store.MemoryScopeAgent, ScopeID: "a",
			Payload: json.RawMessage(`{"m":"x"}`), SourceSessionID: sid, SourceRunID: src, CreatedAt: at}); err != nil {
			t.Fatalf("MemoryPendingEnqueue: %v", err)
		}
	}

	sw := New(st, Config{ChatsMode: "export+prune", ExportDir: dir, Logger: quietLogger, Now: futureHour})
	if res, err := sw.sweepOnce(ctx); err != nil || res.Chats != 1 {
		t.Fatalf("sweepOnce = %d chats, %v; want 1", res.Chats, err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "chats", "*", sid+".json"))
	if len(matches) != 1 {
		t.Fatalf("export glob = %v, want one file", matches)
	}
	blob, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Interrupts []struct {
			InterruptID string `json:"interrupt_id"`
		} `json:"interrupts"`
		Evaluations []struct {
			EvalID string `json:"eval_id"`
		} `json:"evaluations"`
		QueuedMemory []struct {
			ID string `json:"id"`
		} `json:"queued_memory"`
	}
	if err := json.Unmarshal(blob, &got); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, r := range got.Interrupts {
		ids[r.InterruptID] = true
	}
	for _, r := range got.Evaluations {
		ids[r.EvalID] = true
	}
	for _, r := range got.QueuedMemory {
		ids[r.ID] = true
	}
	if len(got.Interrupts) != n || len(got.Evaluations) != n || len(got.QueuedMemory) != 2 || len(ids) != 2*n+2 {
		t.Errorf("export holds %d interrupts, %d evaluations, %d queue rows, %d distinct ids; want %d, %d, 2, %d",
			len(got.Interrupts), len(got.Evaluations), len(got.QueuedMemory), len(ids), n, n, 2*n+2)
	}
	if left, err := st.SnapshotReadMemoryPending(ctx); err != nil || len(left) != 0 {
		t.Errorf("%d queue rows left, %v; want 0", len(left), err)
	}
}
