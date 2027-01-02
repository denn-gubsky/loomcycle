package snapshot

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
)

// sqlmem_test.go — RFC AA Phase 3e: end-to-end snapshot integration for the SQL
// Memory facet. Uses a REAL sqlite-backed *sqlmem.Manager (no external DB) as
// the SqlMemSnapshotter so the full envelope path (capture → JSON → restore) is
// exercised, plus the tier-skip + disabled/back-compat carve-outs.

func newSqlMemManager(t *testing.T) *sqlmem.Manager {
	t.Helper()
	m, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// TestSnapshot_SqlMemRoundTrip: a populated scope survives Capture (with a
// manager) → envelope JSON → Restore (into a fresh manager + store).
func TestSnapshot_SqlMemRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	src := newSqlMemManager(t)
	key := sqlmem.ScopeKey{Tenant: "t1", Scope: "agent", ScopeID: "a1"}

	if _, err := src.Exec(ctx, key, "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)", nil, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := src.Exec(ctx, key, "INSERT INTO notes (body) VALUES (?)", []any{"hi"}, 0); err != nil {
		t.Fatalf("insert: %v", err)
	}

	_, jsonBytes, err := Capture(ctx, s, CaptureOptions{SqlMem: src})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if !strings.Contains(string(jsonBytes), `"sqlmem"`) {
		t.Fatal("envelope is missing the sqlmem section")
	}

	s2, cleanup2 := newTestStore(t)
	defer cleanup2()
	dst := newSqlMemManager(t)
	res, err := Restore(ctx, s2, jsonBytes, RestoreOptions{SqlMem: dst})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.SqlMemScopesRestored != 1 {
		t.Fatalf("SqlMemScopesRestored = %d, want 1 (warnings: %v)", res.SqlMemScopesRestored, res.Warnings)
	}
	q, err := dst.Query(ctx, key, "SELECT body FROM notes", nil)
	if err != nil {
		t.Fatalf("Query restored: %v", err)
	}
	if len(q.Rows) != 1 {
		t.Fatalf("restored %d rows, want 1", len(q.Rows))
	}
	if got, _ := q.Rows[0][0].(string); got != "hi" {
		t.Fatalf("body = %q, want hi", got)
	}
}

// TestSnapshot_SqlMemIntegerFidelity: a large sqlite integer (> 2^53) and its
// storage class survive the JSON envelope round-trip. Regression for the bug
// where sqlite int64 values decoded as float64 — precision loss + typeof drift.
func TestSnapshot_SqlMemIntegerFidelity(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	src := newSqlMemManager(t)
	key := sqlmem.ScopeKey{Tenant: "t1", Scope: "agent", ScopeID: "a1"}

	const bigInt = int64(9007199254740993) // 2^53 + 1 — not representable as float64
	if _, err := src.Exec(ctx, key, "CREATE TABLE t (id INTEGER PRIMARY KEY, big INTEGER, r REAL)", nil, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := src.Exec(ctx, key, "INSERT INTO t (id, big, r) VALUES (?,?,?)", []any{int64(1), bigInt, 1.5}, 0); err != nil {
		t.Fatalf("insert: %v", err)
	}

	_, jsonBytes, err := Capture(ctx, s, CaptureOptions{SqlMem: src})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	s2, cleanup2 := newTestStore(t)
	defer cleanup2()
	dst := newSqlMemManager(t)
	if _, err := Restore(ctx, s2, jsonBytes, RestoreOptions{SqlMem: dst}); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	q, err := dst.Query(ctx, key, "SELECT big, r, typeof(big), typeof(r) FROM t WHERE id=1", nil)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(q.Rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(q.Rows))
	}
	if got, _ := q.Rows[0][0].(int64); got != bigInt {
		t.Fatalf("big = %d, want %d (precision lost through JSON)", got, bigInt)
	}
	if got, _ := q.Rows[0][2].(string); got != "integer" {
		t.Fatalf("typeof(big) = %q, want integer (storage class changed)", got)
	}
	if got, _ := q.Rows[0][3].(string); got != "real" {
		t.Fatalf("typeof(r) = %q, want real", got)
	}
}

// TestSnapshot_SqlMemAbsentWhenDisabled: no SqlMem ⇒ no section (byte-compatible
// with a pre-3e envelope).
func TestSnapshot_SqlMemAbsentWhenDisabled(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	_, jsonBytes, err := Capture(ctx, s, CaptureOptions{})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if strings.Contains(string(jsonBytes), `"sqlmem"`) {
		t.Fatalf("envelope contains a sqlmem section despite SqlMem=nil: %s", jsonBytes)
	}
}

// TestSnapshot_SqlMemCrossTierSkipped: a postgres-tier section restored into a
// sqlite manager is skipped (with a warning), not applied.
func TestSnapshot_SqlMemCrossTierSkipped(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	src := newSqlMemManager(t)
	key := sqlmem.ScopeKey{Tenant: "t1", Scope: "agent", ScopeID: "a1"}
	if _, err := src.Exec(ctx, key, "CREATE TABLE t (id INTEGER)", nil, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, jsonBytes, err := Capture(ctx, s, CaptureOptions{SqlMem: src})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	// Re-tag the section as postgres, then re-export.
	var env Envelope
	if err := json.Unmarshal(jsonBytes, &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Sections.SqlMem == nil {
		t.Fatal("captured envelope had no sqlmem section to re-tag")
	}
	env.Sections.SqlMem.Tier = "postgres"
	retagged, err := Export(&env)
	if err != nil {
		t.Fatalf("re-export: %v", err)
	}

	s2, cleanup2 := newTestStore(t)
	defer cleanup2()
	dst := newSqlMemManager(t) // sqlite
	res, err := Restore(ctx, s2, retagged, RestoreOptions{SqlMem: dst})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.SqlMemScopesRestored != 0 {
		t.Fatalf("SqlMemScopesRestored = %d, want 0 (cross-tier must skip)", res.SqlMemScopesRestored)
	}
	if !warningsContain(res.Warnings, "tier") {
		t.Fatalf("expected a tier-mismatch warning, got: %v", res.Warnings)
	}
}

// TestSnapshot_SqlMemPresentButDisabledOnRestore: a section present in the
// archive but no manager on the restoring host ⇒ a skip warning, not an error.
func TestSnapshot_SqlMemPresentButDisabledOnRestore(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	src := newSqlMemManager(t)
	key := sqlmem.ScopeKey{Tenant: "t1", Scope: "agent", ScopeID: "a1"}
	if _, err := src.Exec(ctx, key, "CREATE TABLE t (id INTEGER)", nil, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, jsonBytes, err := Capture(ctx, s, CaptureOptions{SqlMem: src})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	s2, cleanup2 := newTestStore(t)
	defer cleanup2()
	res, err := Restore(ctx, s2, jsonBytes, RestoreOptions{}) // no SqlMem
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.SqlMemScopesRestored != 0 {
		t.Fatalf("SqlMemScopesRestored = %d, want 0", res.SqlMemScopesRestored)
	}
	if !warningsContain(res.Warnings, "not enabled") {
		t.Fatalf("expected a 'not enabled' warning, got: %v", res.Warnings)
	}
}

// TestSnapshot_SqlMemPerScopeCap: a scope whose dump exceeds the per-scope cap
// is excluded from the snapshot and recorded in SkippedScopes; small scopes are
// captured normally; restore warns about the skip and does not restore it.
func TestSnapshot_SqlMemPerScopeCap(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	src := newSqlMemManager(t)
	small := sqlmem.ScopeKey{Tenant: "t1", Scope: "agent", ScopeID: "small"}
	big := sqlmem.ScopeKey{Tenant: "t1", Scope: "agent", ScopeID: "big"}
	if _, err := src.Exec(ctx, small, "CREATE TABLE t (x TEXT)", nil, 0); err != nil {
		t.Fatalf("create small: %v", err)
	}
	if _, err := src.Exec(ctx, small, "INSERT INTO t VALUES ('s')", nil, 0); err != nil {
		t.Fatalf("insert small: %v", err)
	}
	if _, err := src.Exec(ctx, big, "CREATE TABLE t (x TEXT)", nil, 0); err != nil {
		t.Fatalf("create big: %v", err)
	}
	blob := strings.Repeat("y", 300)
	for i := 0; i < 100; i++ { // ~30 KB dump, well over the 4 KB cap
		if _, err := src.Exec(ctx, big, "INSERT INTO t VALUES (?)", []any{blob}, 0); err != nil {
			t.Fatalf("fill big: %v", err)
		}
	}

	captured, err := CaptureReport(ctx, s, CaptureOptions{SqlMem: src, SqlMemMaxScopeBytes: 4096})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	jsonBytes := captured.JSON
	if w := captured.Warnings; len(w) != 1 || !strings.Contains(w[0], "sqlmem scope t1/agent/big is NOT in this snapshot") {
		t.Errorf("capture warnings = %q, want one naming the scope left out", w)
	}
	var env Envelope
	if err := json.Unmarshal(jsonBytes, &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	sec := env.Sections.SqlMem
	if sec == nil {
		t.Fatal("no sqlmem section")
	}
	if len(sec.Scopes) != 1 || sec.Scopes[0].ScopeID != "small" {
		t.Fatalf("kept scopes = %+v, want only [small]", sec.Scopes)
	}
	if len(sec.SkippedScopes) != 1 || sec.SkippedScopes[0].ScopeID != "big" || sec.SkippedScopes[0].Bytes <= 4096 {
		t.Fatalf("skipped scopes = %+v, want [big > 4096 bytes]", sec.SkippedScopes)
	}

	s2, cleanup2 := newTestStore(t)
	defer cleanup2()
	dst := newSqlMemManager(t)
	res, err := Restore(ctx, s2, jsonBytes, RestoreOptions{SqlMem: dst})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.SqlMemScopesRestored != 1 {
		t.Fatalf("SqlMemScopesRestored = %d, want 1 (only the small scope)", res.SqlMemScopesRestored)
	}
	if q, err := dst.Query(ctx, small, "SELECT x FROM t", nil); err != nil || len(q.Rows) != 1 {
		t.Fatalf("small scope not restored: err=%v rows=%v", err, q)
	}
	if _, err := dst.Query(ctx, big, "SELECT x FROM t", nil); err == nil {
		t.Fatal("big scope was restored despite exceeding the cap")
	}
	if !warningsContain(res.Warnings, "SKIPPED") {
		t.Fatalf("expected a skip warning on restore, got: %v", res.Warnings)
	}
}

func warningsContain(ws []string, sub string) bool {
	for _, w := range ws {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}

// The envelope carries a scope's document plane as the dump's document tail, so
// a restore lands the Document tool's tables back on their own plane (the
// <scope>.doc.db file on sqlite) and the agent's tables on theirs. Dropping the
// tail in the envelope put every document table in the agent plane on restore,
// where nothing that reads documents looks.
func TestSnapshot_SqlMemKeepsTheDocumentPlaneApart(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	src := newSqlMemManager(t)
	key := sqlmem.ScopeKey{Tenant: "t1", Scope: "user", ScopeID: "u1"}
	for _, stmt := range []string{"CREATE TABLE notes (body TEXT)", "INSERT INTO notes VALUES ('agent')"} {
		if _, err := src.Exec(ctx, key, stmt, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{"CREATE TABLE documents (id TEXT PRIMARY KEY)", "INSERT INTO documents VALUES ('d1')"} {
		if _, err := src.DocPlane().Exec(ctx, key, stmt, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	// What the Document tool's provisioning ends with: the plane is the scope's.
	if err := src.DocPlane().AdoptAgentTables(ctx, key, []string{"documents"}); err != nil {
		t.Fatal(err)
	}

	_, jsonBytes, err := Capture(ctx, s, CaptureOptions{SqlMem: src})
	if err != nil {
		t.Fatal(err)
	}
	s2, cleanup2 := newTestStore(t)
	defer cleanup2()
	dst := newSqlMemManager(t)
	res, err := Restore(ctx, s2, jsonBytes, RestoreOptions{SqlMem: dst})
	if err != nil || res.SqlMemScopesRestored != 1 {
		t.Fatalf("Restore = %+v, %v", res, err)
	}
	if q, err := dst.DocPlane().Query(ctx, key, "SELECT id FROM documents", nil); err != nil || len(q.Rows) != 1 {
		t.Errorf("document plane after the restore: %v, %v; want the document", q, err)
	}
	if held, err := dst.AgentPlaneTables(ctx, key, []string{"documents"}); err != nil || len(held) != 0 {
		t.Errorf("the restore put %v on the agent plane (%v)", held, err)
	}
	if q, err := dst.Query(ctx, key, "SELECT body FROM notes", nil); err != nil || len(q.Rows) != 1 {
		t.Errorf("agent plane after the restore: %v, %v; want the agent's row", q, err)
	}
}
