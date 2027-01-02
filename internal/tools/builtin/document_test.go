package builtin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func documentFixture(t *testing.T) (*Document, context.Context, store.Store) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "doc-agent")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt"})
	return &Document{Store: s, SqlMem: mgr, Bus: channels.NewBus()}, withDocSyncGrant(ctx), s
}

func docExec(t *testing.T, d *Document, ctx context.Context, body string) (map[string]any, tools.Result) {
	t.Helper()
	res, err := d.Execute(ctx, json.RawMessage(body))
	if err != nil {
		t.Fatalf("Execute hard error: %v", err)
	}
	var out map[string]any
	if !res.IsError {
		_ = json.Unmarshal([]byte(res.Text), &out)
	}
	return out, res
}

// TestDocumentBody_TenantIsolated: a chunk body written under tenant A lands in
// tenant A's base-memory partition (readable by A's get_chunk) and NOT the
// legacy "" partition where the pre-RFC-BL code wrote every body. Fails on the
// pre-stamp code (body under "" → the tenant-A probe misses, the "" probe hits).
func TestDocumentBody_TenantIsolated(t *testing.T) {
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	d := &Document{Store: s, SqlMem: mgr, Bus: channels.NewBus()}

	ctxA := tools.WithRunIdentity(
		tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "doc-agent"),
		tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "A"})

	// Tenant A creates a document + a chunk carrying a body.
	out, res := docExec(t, d, ctxA, `{"op":"create_document","scope":"agent","title":"D"}`)
	if res.IsError {
		t.Fatalf("create_document(A): %s", res.Text)
	}
	docID := out["document_id"].(string)
	root := out["root_chunk_id"].(string)
	out, res = docExec(t, d, ctxA, `{"op":"create_chunk","scope":"agent","document_id":"`+docID+`","parent_id":"`+root+`","title":"c","body":"SECRET-A"}`)
	if res.IsError {
		t.Fatalf("create_chunk(A): %s", res.Text)
	}
	cid := out["id"].(string)

	// get_chunk under A returns the body (write + read align within the tenant).
	out, res = docExec(t, d, ctxA, `{"op":"get_chunk","scope":"agent","id":"`+cid+`"}`)
	if res.IsError || out["body"] != "SECRET-A" {
		t.Fatalf("get_chunk(A) body = %v, want SECRET-A (res=%s)", out["body"], res.Text)
	}

	// The body row lives in tenant A's base-memory partition ...
	bodyKey := chunkBodyKey(cid)
	if _, err := s.MemoryGet(context.Background(), "A", store.MemoryScopeAgent, "doc-agent", bodyKey); err != nil {
		t.Errorf("chunk body not under tenant A partition: %v", err)
	}
	// ... and NOT under the legacy "" partition (where the pre-BL code wrote it).
	if _, err := s.MemoryGet(context.Background(), "", store.MemoryScopeAgent, "doc-agent", bodyKey); !errors.As(err, new(*store.ErrNotFound)) {
		t.Errorf("chunk body leaked into the \"\" partition; got err=%v", err)
	}
}

func TestDocument_EndToEnd(t *testing.T) {
	d, ctx, s := documentFixture(t)

	// create_document with a Path-tree name.
	out, res := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"Launch plan","path":"/docs/launch"}`)
	if res.IsError {
		t.Fatalf("create_document: %q", res.Text)
	}
	docID, _ := out["document_id"].(string)
	root, _ := out["root_chunk_id"].(string)
	if docID == "" || root == "" || out["path"] != "/docs/launch" {
		t.Fatalf("create_document out = %s", res.Text)
	}
	// The Path-tree dirent exists (agent scope).
	if _, derr := s.DirentGet(context.Background(), "tnt", "agent", "doc-agent", "/docs/", "launch"); derr != nil {
		t.Errorf("document dirent not registered: %v", derr)
	}

	// create a chunk under the root.
	out, res = docExec(t, d, ctx, `{"op":"create_chunk","scope":"agent","document_id":"`+docID+`","parent_id":"`+root+`","type":"publication","title":"Day 1","body":"# hi","status":"draft"}`)
	if res.IsError {
		t.Fatalf("create_chunk: %q", res.Text)
	}
	chunkID, _ := out["id"].(string)
	if out["title"] != "Day 1" || out["type"] != "publication" || out["body"] != "# hi" || int(out["revision"].(float64)) != 1 {
		t.Errorf("chunk out = %s", res.Text)
	}

	// query by type+status.
	out, res = docExec(t, d, ctx, `{"op":"query_chunks","scope":"agent","type":"publication","status":"draft"}`)
	if res.IsError {
		t.Fatalf("query_chunks: %q", res.Text)
	}
	if rows, _ := out["chunks"].([]any); len(rows) != 1 {
		t.Errorf("query by type/status = %s", res.Text)
	}

	// query by under_path (the Path glue).
	out, res = docExec(t, d, ctx, `{"op":"query_chunks","scope":"agent","under_path":"/docs"}`)
	if res.IsError {
		t.Fatalf("query under_path: %q", res.Text)
	}
	if rows, _ := out["chunks"].([]any); len(rows) != 2 { // root + Day 1
		t.Errorf("under_path /docs = %d chunks, want 2: %s", len(rows), res.Text)
	}

	// get_document by path.
	out, res = docExec(t, d, ctx, `{"op":"get_document","scope":"agent","path":"/docs/launch"}`)
	if res.IsError || out["document_id"] != docID {
		t.Errorf("get_document by path = %s", res.Text)
	}
	_ = chunkID
}

func TestDocument_UpdateRevisionConflict(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	docID := out["document_id"].(string)
	root := out["root_chunk_id"].(string)
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"c","body":"x"}`)
	cid := out["id"].(string)

	// Correct revision (1) succeeds, bumps to 2.
	out, res := docExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+cid+`","revision":1,"body":"y"}`)
	if res.IsError || int(out["revision"].(float64)) != 2 || out["body"] != "y" {
		t.Fatalf("update rev1: %s", res.Text)
	}
	// Stale revision (1 again) conflicts.
	_, res = docExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+cid+`","revision":1,"body":"z"}`)
	if !res.IsError || !strings.Contains(res.Text, "revision conflict") {
		t.Errorf("stale revision should conflict; got %q", res.Text)
	}
}

func TestDocument_DeleteChunkCascade(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	docID := out["document_id"].(string)
	root := out["root_chunk_id"].(string)
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"parent","body":"p"}`)
	parent := out["id"].(string)
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+parent+`","title":"child","body":"c"}`)
	child := out["id"].(string)

	out, res := docExec(t, d, ctx, `{"op":"delete_chunk","scope":"user","id":"`+parent+`"}`)
	if res.IsError || int(out["cascade_deleted_descendants"].(float64)) != 1 {
		t.Fatalf("delete cascade: %s", res.Text)
	}
	// Both parent + child gone (rows AND bodies).
	if _, r := docExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+parent+`"}`); !r.IsError {
		t.Errorf("parent should be gone")
	}
	if _, r := docExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+child+`"}`); !r.IsError {
		t.Errorf("child should be gone (cascade)")
	}
}

func TestDocument_EdgesAndTypes(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	docID := out["document_id"].(string)
	root := out["root_chunk_id"].(string)
	mk := func(title string) string {
		o, _ := docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"`+title+`","body":""}`)
		return o["id"].(string)
	}
	a, b := mk("a"), mk("b")
	if _, r := docExec(t, d, ctx, `{"op":"link_chunks","scope":"user","from_id":"`+a+`","to_id":"`+b+`","kind":"promotes"}`); r.IsError {
		t.Fatalf("link: %q", r.Text)
	}
	// Verify via the sql escape hatch.
	out, res := docExec(t, d, ctx, `{"op":"query_chunks","scope":"user","sql":"SELECT from_id, to_id, kind FROM chunk_edges"}`)
	if res.IsError {
		t.Fatalf("sql edge query: %q", res.Text)
	}
	if rows, _ := out["rows"].([]any); len(rows) != 1 {
		t.Errorf("expected 1 edge, got %s", res.Text)
	}
	if _, r := docExec(t, d, ctx, `{"op":"unlink_chunks","scope":"user","from_id":"`+a+`","to_id":"`+b+`","kind":"promotes"}`); r.IsError {
		t.Fatalf("unlink: %q", r.Text)
	}
	// types
	if _, r := docExec(t, d, ctx, `{"op":"define_type","scope":"user","name":"publication","fields":[{"name":"platform","type":"string"}]}`); r.IsError {
		t.Fatalf("define_type: %q", r.Text)
	}
	out, res = docExec(t, d, ctx, `{"op":"list_types","scope":"user"}`)
	if res.IsError {
		t.Fatalf("list_types: %q", res.Text)
	}
	if ts, _ := out["types"].([]any); len(ts) != 1 {
		t.Errorf("expected 1 type, got %s", res.Text)
	}
}

// Tenant + scope isolation: a doc in tenant "tnt" agent scope is invisible to
// another tenant (separate SQL Memory scope DB), and to the user scope.
func TestDocument_ScopeTenantIsolation(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"secret"}`)
	docID := out["document_id"].(string)

	// Different tenant → its agent-scope DB doesn't have the doc.
	ctxB := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "doc-agent")
	ctxB = tools.WithRunIdentity(ctxB, tools.RunIdentityValue{AgentID: "a", TenantID: "other"})
	if _, r := docExec(t, d, ctxB, `{"op":"get_document","scope":"agent","id":"`+docID+`"}`); !r.IsError {
		t.Errorf("cross-tenant get_document must 404; got %q", r.Text)
	}
	// Same tenant, user scope → different DB, doesn't have the agent-scope doc.
	if _, r := docExec(t, d, ctx, `{"op":"get_document","scope":"user","id":"`+docID+`"}`); !r.IsError {
		t.Errorf("cross-scope get_document must 404; got %q", r.Text)
	}
	// The owner sees it.
	if _, r := docExec(t, d, ctx, `{"op":"get_document","scope":"agent","id":"`+docID+`"}`); r.IsError {
		t.Errorf("owner should see its doc: %q", r.Text)
	}
}

// TestDocument_TenantScopeRoundTrips replaces TestDocument_TenantScopeRefused:
// scope=tenant is real as of RFC BL P4b.
//
// A document is split across two planes — structure in SQL Memory, chunk BODIES
// in k/v Memory — and the two take DIFFERENT scope ids for the tenant scope (the
// tenant vs ""), each for its own reason. This asserts the round trip through both
// halves, because a mismatch between them shows up as a document whose structure
// exists and whose text is empty, which is exactly the failure this store has
// already had once.
func TestDocument_TenantScopeRoundTrips(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	// The tenant scope is GATED on BOTH planes — structure in SQL Memory, chunk
	// bodies in Memory — so the round trip needs both grants.
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"agent", "user", "tenant"}}
	})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"agent", "user", "tenant"}}
	})

	out, r := docExec(t, d, ctx, `{"op":"create_document","scope":"tenant","title":"Tenant handbook"}`)
	if r.IsError {
		t.Fatalf("create_document scope=tenant: %s", r.Text)
	}
	docID, _ := out["document_id"].(string)
	rootID, _ := out["root_chunk_id"].(string)
	if docID == "" {
		t.Fatalf("no document id in %v", out)
	}

	// A body write + read exercises the Memory half under the tenant partition.
	if rootID != "" {
		if _, r := docExec(t, d, ctx, `{"op":"update_chunk","scope":"tenant","id":"`+rootID+`","body":"shared reference text","revision":1}`); r.IsError {
			t.Fatalf("update_chunk scope=tenant: %s", r.Text)
		}
		got, r := docExec(t, d, ctx, `{"op":"get_chunk","scope":"tenant","id":"`+rootID+`"}`)
		if r.IsError {
			t.Fatalf("get_chunk scope=tenant: %s", r.Text)
		}
		if body, _ := got["body"].(string); !strings.Contains(body, "shared reference text") {
			t.Errorf("the chunk body did not survive the tenant round trip: %q — the two planes' scope ids disagree", body)
		}
	}

	// And it must be visible via the tenant scope, not the user scope.
	if _, r := docExec(t, d, ctx, `{"op":"get_document","scope":"tenant","id":"`+docID+`"}`); r.IsError {
		t.Errorf("get_document scope=tenant: %s", r.Text)
	}
	if _, r := docExec(t, d, ctx, `{"op":"get_document","scope":"user","id":"`+docID+`"}`); !r.IsError {
		t.Error("a tenant document must NOT be reachable through the user scope — the scopes would not be isolated")
	}
}

// TestDocument_UnknownScopeRefused: the closed set still refuses anything outside
// it, and the message names what IS valid.
func TestDocument_UnknownScopeRefused(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	_, r := docExec(t, d, ctx, `{"op":"create_document","scope":"session","title":"x"}`)
	if !r.IsError {
		t.Fatal("an unknown scope must be refused")
	}
	for _, want := range []string{"agent", "user", "tenant"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("the refusal should list %q as valid: %q", want, r.Text)
		}
	}
}

func TestDocument_SqlEscapeHatchGated(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`) // ensure schema exists
	// ATTACH must be refused by the SQL Memory validator.
	if _, r := docExec(t, d, ctx, `{"op":"query_chunks","scope":"user","sql":"ATTACH DATABASE 'x' AS y"}`); !r.IsError {
		t.Errorf("ATTACH via the sql escape hatch must be refused; got %q", r.Text)
	}
}

func TestDocument_RequiresSqlMem(t *testing.T) {
	d := &Document{} // no Store, no SqlMem
	res, _ := d.Execute(authz.WithMode(context.Background(), authz.ModeCompat), json.RawMessage(`{"op":"create_document","title":"x"}`))
	if !res.IsError || !strings.Contains(res.Text, "SQL Memory") {
		t.Errorf("Document without SQL Memory should refuse; got %q", res.Text)
	}
}

// Regression (review #1): open mode (empty tenant) must work — SQL Memory
// rejects an empty tenant, so the tool canonicalizes ""→"default" for SQL
// (sqlScopeTenant) while dirents use the raw tenant.
func TestDocument_OpenModeEmptyTenant(t *testing.T) {
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	d := &Document{Store: s, SqlMem: mgr, Bus: channels.NewBus()}
	// No TenantID (open / single-token mode).
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "a1")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "u1"})

	out, res := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"open","path":"/o/x"}`)
	if res.IsError {
		t.Fatalf("create_document in open mode failed: %q", res.Text)
	}
	docID := out["document_id"].(string)
	if _, r := docExec(t, d, ctx, `{"op":"get_document","scope":"user","id":"`+docID+`"}`); r.IsError {
		t.Errorf("get_document in open mode failed: %q", r.Text)
	}
	// The dirent is at the RAW (empty) tenant — get_document by path resolves it.
	if _, r := docExec(t, d, ctx, `{"op":"get_document","scope":"user","path":"/o/x"}`); r.IsError {
		t.Errorf("get_document by path in open mode failed: %q", r.Text)
	}
}

// Regression (review #2): moving a chunk into its own subtree must be refused
// (a parent_id cycle would make delete_chunk's descendant walk non-terminating).
func TestDocument_MoveChunkCycleRefused(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	docID := out["document_id"].(string)
	root := out["root_chunk_id"].(string)
	mk := func(parent, title string) string {
		o, _ := docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+parent+`","title":"`+title+`","body":""}`)
		return o["id"].(string)
	}
	a := mk(root, "a")
	b := mk(a, "b") // b is a descendant of a
	// move a under b → cycle → refuse.
	if _, r := docExec(t, d, ctx, `{"op":"move_chunk","scope":"user","id":"`+a+`","new_parent_id":"`+b+`"}`); !r.IsError {
		t.Fatalf("move into own subtree must be refused; got %q", r.Text)
	}
	// move a under itself → refuse.
	if _, r := docExec(t, d, ctx, `{"op":"move_chunk","scope":"user","id":"`+a+`","new_parent_id":"`+a+`"}`); !r.IsError {
		t.Errorf("move under self must be refused")
	}
	// a is intact, and delete_chunk(a) terminates (no hang) and cascades b.
	// (Can't delete the root chunk directly now — that's delete_document.)
	out, r := docExec(t, d, ctx, `{"op":"delete_chunk","scope":"user","id":"`+a+`"}`)
	if r.IsError {
		t.Fatalf("delete after refused move: %q", r.Text)
	}
	if int(out["cascade_deleted_descendants"].(float64)) != 1 { // b
		t.Errorf("cascade count = %v, want 1", out["cascade_deleted_descendants"])
	}
}

// Regression (review #4): delete_document BY ID must also remove the Path-tree
// dirent (no dangling name).
func TestDocument_DeleteByIDCleansDirent(t *testing.T) {
	d, ctx, s := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"D","path":"/docs/d"}`)
	docID := out["document_id"].(string)
	// dirent exists.
	if _, derr := s.DirentGet(context.Background(), "tnt", "agent", "doc-agent", "/docs/", "d"); derr != nil {
		t.Fatalf("dirent missing pre-delete: %v", derr)
	}
	// delete by ID (no path).
	if _, r := docExec(t, d, ctx, `{"op":"delete_document","scope":"agent","id":"`+docID+`"}`); r.IsError {
		t.Fatalf("delete_document: %q", r.Text)
	}
	// dirent is gone (no dangling name).
	if _, derr := s.DirentGet(context.Background(), "tnt", "agent", "doc-agent", "/docs/", "d"); derr == nil {
		t.Errorf("dirent should be removed after delete-by-id")
	}
}

// TestDocument_Postgres exercises the Document tool's SQL against the POSTGRES
// SQL Memory tier (the sqlite contract runs everywhere; this catches
// sqlite-vs-postgres parity bugs in the DDL / `?` rebind / type coercion — the
// class that bit Plan 1's DirentMove). Gated on the aux DSN; runs in CI's
// go-postgres job. (Dirents + bodies stay sqlite — only the structure tier is
// PG here, which is the parity surface under test.)
func TestDocument_Postgres(t *testing.T) {
	dsn := os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN")
	if dsn == "" {
		t.Skip("set LOOMCYCLE_TEST_SQLMEM_PG_DSN to run the Document postgres-tier parity test")
	}
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	dropAllSqlmemScopes(t, raw)
	mgr, err := sqlmem.NewPostgres(context.Background(), sqlmem.Config{PgDSN: dsn, StatementTimeoutMS: 30000, MaxRows: 1000})
	if err != nil {
		t.Fatalf("NewPostgres: %v", err)
	}
	t.Cleanup(func() {
		_ = mgr.Close()
		dropAllSqlmemScopes(t, raw)
		_ = raw.Close()
	})
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d := &Document{Store: s, SqlMem: mgr, Bus: channels.NewBus()}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "pg-doc")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "u1", TenantID: "tnt"})

	out, res := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"PG"}`)
	if res.IsError {
		t.Fatalf("create_document(pg): %q", res.Text)
	}
	docID := out["document_id"].(string)
	root := out["root_chunk_id"].(string)
	// root-level append (parent_id IS NULL branch) + a parented chunk.
	out, res = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","type":"pub","status":"draft","title":"c1","body":"b"}`)
	if res.IsError {
		t.Fatalf("create_chunk(pg): %q", res.Text)
	}
	c1 := out["id"].(string)
	if int(out["revision"].(float64)) != 1 {
		t.Errorf("pg revision = %v", out["revision"])
	}
	// query by type/status (BIGINT/INTEGER columns + ? rebind).
	out, res = docExec(t, d, ctx, `{"op":"query_chunks","scope":"user","type":"pub","status":"draft"}`)
	if res.IsError {
		t.Fatalf("query(pg): %q", res.Text)
	}
	if rows, _ := out["chunks"].([]any); len(rows) != 1 {
		t.Errorf("pg query by type = %s", res.Text)
	}
	// export_md (Markdown render) on pg — exercises the documents/chunks SELECTs
	// and the chunk_edges `from_id IN (SELECT ...)` subquery + ? rebind.
	out, res = docExec(t, d, ctx, `{"op":"export_md","scope":"user","document_id":"`+docID+`"}`)
	if res.IsError || !strings.Contains(out["markdown"].(string), "## c1") {
		t.Errorf("pg export_md = %s", res.Text)
	}
	// import_md (Markdown round-trip) on pg — exercises createDocument/createChunk
	// + the `UPDATE chunks SET type, status` and root_chunk_id SELECT rebind.
	{
		mdReq, _ := json.Marshal(map[string]any{"op": "import_md", "scope": "user", "markdown": out["markdown"]})
		io, ir := docExec(t, d, ctx, string(mdReq))
		if ir.IsError || io["document_id"] == "" || io["document_id"] == docID {
			t.Errorf("pg import_md = %s", ir.Text)
		}
	}
	// update revision (atomic bump + RowsAffected gate on pg).
	out, res = docExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+c1+`","revision":1,"status":"published"}`)
	if res.IsError || int(out["revision"].(float64)) != 2 {
		t.Fatalf("update(pg): %s", res.Text)
	}
	if _, r := docExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+c1+`","revision":1,"body":"x"}`); !r.IsError {
		t.Errorf("pg stale revision should conflict")
	}
	// delete_chunk cascade (BFS + txn) on pg: c1 is a leaf, cascade 0.
	out, res = docExec(t, d, ctx, `{"op":"delete_chunk","scope":"user","id":"`+c1+`"}`)
	if res.IsError || int(out["cascade_deleted_descendants"].(float64)) != 0 {
		t.Errorf("pg delete_chunk = %s", res.Text)
	}
	// delete_document (transactional, bidirectional edge sweep) on pg.
	out, res = docExec(t, d, ctx, `{"op":"delete_document","scope":"user","id":"`+docID+`"}`)
	if res.IsError {
		t.Errorf("pg delete_document = %s", res.Text)
	}
}

// RFC AM Phase 2: export_md renders the chunk hierarchy to Markdown — heading
// level = depth, round-trippable metadata + edges as HTML comments by default,
// clean Markdown with include_metadata:false.
func TestDocument_ExportMD(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Plan"}`)
	docID := out["document_id"].(string)
	root := out["root_chunk_id"].(string)
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"Intro","type":"section","status":"draft","body":"hello **world**"}`)
	intro := out["id"].(string)
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+intro+`","title":"Detail","body":"deep"}`)
	detail := out["id"].(string)
	docExec(t, d, ctx, `{"op":"link_chunks","scope":"user","from_id":"`+intro+`","to_id":"`+detail+`","kind":"cites"}`)

	// Default export: metadata-rich, round-trippable.
	out, res := docExec(t, d, ctx, `{"op":"export_md","scope":"user","document_id":"`+docID+`"}`)
	if res.IsError {
		t.Fatalf("export_md: %q", res.Text)
	}
	if out["title"] != "Plan" {
		t.Errorf("title = %v", out["title"])
	}
	md, _ := out["markdown"].(string)
	// Heading level reflects depth: root H1, Intro H2, Detail H3.
	for _, want := range []string{"# Plan", "## Intro", "### Detail", "hello **world**", "deep"} {
		if !strings.Contains(md, want) {
			t.Errorf("export_md missing %q:\n%s", want, md)
		}
	}
	// Metadata comment carries the chunk id + type/status.
	if !strings.Contains(md, "<!-- loom: ") || !strings.Contains(md, intro) || !strings.Contains(md, `"type":"section"`) {
		t.Errorf("export_md missing metadata comment:\n%s", md)
	}
	// Edges trailer present (the graph edge, not the parent-child hierarchy).
	if !strings.Contains(md, "<!-- loom-edges:") || !strings.Contains(md, intro+" -> "+detail+" [cites]") {
		t.Errorf("export_md missing edges block:\n%s", md)
	}

	// Clean export: no loom comments, no edges, but the content + headings stay.
	out, res = docExec(t, d, ctx, `{"op":"export_md","scope":"user","document_id":"`+docID+`","include_metadata":false}`)
	if res.IsError {
		t.Fatalf("export_md clean: %q", res.Text)
	}
	md, _ = out["markdown"].(string)
	if strings.Contains(md, "<!-- loom") {
		t.Errorf("clean export_md must have no loom comments:\n%s", md)
	}
	if !strings.Contains(md, "## Intro") || !strings.Contains(md, "hello **world**") {
		t.Errorf("clean export_md missing content:\n%s", md)
	}
}

// RFC AM review hardening: a newline in a chunk title must not split the
// heading line, and sibling/nesting order must be deterministic.
func TestDocument_ExportMD_HeadingAndOrder(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Doc"}`)
	docID := out["document_id"].(string)
	root := out["root_chunk_id"].(string)
	// A title with an embedded newline (pos 0 under root).
	docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"line one\nline two","body":"b"}`)
	// Siblings A (pos 1), B (pos 2); A gets children A1, A2.
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"A","body":""}`)
	a := out["id"].(string)
	docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"B","body":""}`)
	docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+a+`","title":"A1","body":""}`)
	docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+a+`","title":"A2","body":""}`)

	out, res := docExec(t, d, ctx, `{"op":"export_md","scope":"user","document_id":"`+docID+`","include_metadata":false}`)
	if res.IsError {
		t.Fatalf("export_md: %q", res.Text)
	}
	md := out["markdown"].(string)
	// Fail-before: the old heading wrote the raw title, splitting it across lines.
	if strings.Contains(md, "line one\nline two") {
		t.Errorf("newline in title split the heading line:\n%s", md)
	}
	if !strings.Contains(md, "## line one line two") {
		t.Errorf("expected a single-line heading for the newline title:\n%s", md)
	}
	// Deterministic depth-first order: A, then its children A1, A2, then B.
	iA := strings.Index(md, "## A\n")
	iA1 := strings.Index(md, "### A1")
	iA2 := strings.Index(md, "### A2")
	iB := strings.Index(md, "## B")
	if !(iA >= 0 && iA < iA1 && iA1 < iA2 && iA2 < iB) {
		t.Errorf("sibling/nesting order wrong (A=%d A1=%d A2=%d B=%d):\n%s", iA, iA1, iA2, iB, md)
	}
}

// RFC AM Phase 3: import_md is the deterministic inverse of export_md —
// export → import (new doc) → re-export must be structurally identical, and the
// graph edge must survive (remapped to the new chunk ids).
func TestDocument_ImportMD_RoundTrip(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Plan"}`)
	docID := out["document_id"].(string)
	root := out["root_chunk_id"].(string)
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"A","type":"section","status":"draft","body":"alpha **body**"}`)
	a := out["id"].(string)
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+a+`","title":"A1","body":"nested"}`)
	a1 := out["id"].(string)
	docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"B","body":""}`)
	docExec(t, d, ctx, `{"op":"link_chunks","scope":"user","from_id":"`+a+`","to_id":"`+a1+`","kind":"cites"}`)

	// Metadata-rich export → import into a NEW document.
	out, res := docExec(t, d, ctx, `{"op":"export_md","scope":"user","document_id":"`+docID+`"}`)
	if res.IsError {
		t.Fatalf("export_md: %q", res.Text)
	}
	md1 := out["markdown"].(string)
	reqB, _ := json.Marshal(map[string]any{"op": "import_md", "scope": "user", "markdown": md1})
	out, res = docExec(t, d, ctx, string(reqB))
	if res.IsError {
		t.Fatalf("import_md: %q", res.Text)
	}
	newDoc := out["document_id"].(string)
	if newDoc == "" || newDoc == docID {
		t.Fatalf("import_md (no document_id) must create a NEW document: %s", res.Text)
	}
	if int(out["chunks_created"].(float64)) != 4 {
		t.Errorf("chunks_created = %v, want 4 (root + A + A1 + B): %s", out["chunks_created"], res.Text)
	}

	// Clean re-export of the new doc must equal a clean export of the original.
	out, _ = docExec(t, d, ctx, `{"op":"export_md","scope":"user","document_id":"`+docID+`","include_metadata":false}`)
	md0 := out["markdown"].(string)
	out, res = docExec(t, d, ctx, `{"op":"export_md","scope":"user","document_id":"`+newDoc+`","include_metadata":false}`)
	if res.IsError {
		t.Fatalf("re-export: %q", res.Text)
	}
	if md2 := out["markdown"].(string); md2 != md0 {
		t.Errorf("round-trip structural mismatch:\n--- original ---\n%s\n--- reimported ---\n%s", md0, md2)
	}
	// The graph edge was recreated (remapped) — the metadata-rich re-export has it.
	out, _ = docExec(t, d, ctx, `{"op":"export_md","scope":"user","document_id":"`+newDoc+`"}`)
	if !strings.Contains(out["markdown"].(string), "[cites]") {
		t.Errorf("edge not recreated on import:\n%s", out["markdown"])
	}
}

// TestDocument_ExportImport_MediaChunks covers RFC BO P4: export renders a
// mermaid chunk as a ```mermaid fence and an image chunk as a self-contained
// data-URL, and import reconstructs both (mermaid source unwrapped; image bytes
// re-attached to a type=image chunk) — including on a CLEAN (no-metadata) export
// where the type must be inferred purely from the rendered form.
func TestDocument_ExportImport_MediaChunks(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Media"}`)
	docID := out["document_id"].(string)
	root := out["root_chunk_id"].(string)

	// A mermaid chunk (body = source).
	docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"Flow","type":"mermaid","body":"graph TD\n  A --> B"}`)
	// An image chunk (create + set_asset).
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+docID+`","parent_id":"`+root+`","title":"Shot","body":"a caption"}`)
	img := out["id"].(string)
	rawImg := []byte{0x89, 0x50, 0x4e, 0x47, 0xff, 0xfe, 0x10, 0x20}
	b64 := base64.StdEncoding.EncodeToString(rawImg)
	if _, r := docExec(t, d, ctx, `{"op":"set_asset","scope":"user","id":"`+img+`","media_type":"image/png","data":"`+b64+`"}`); r.IsError {
		t.Fatalf("set_asset: %s", r.Text)
	}

	// Export (clean — no loom metadata; type must be inferred from the form).
	out, res := docExec(t, d, ctx, `{"op":"export_md","scope":"user","document_id":"`+docID+`","include_metadata":false}`)
	if res.IsError {
		t.Fatalf("export_md: %s", res.Text)
	}
	md := out["markdown"].(string)
	if !strings.Contains(md, "```mermaid\ngraph TD\n  A --> B\n```") {
		t.Errorf("mermaid chunk not exported as a fence:\n%s", md)
	}
	if !strings.Contains(md, "![a caption](data:image/png;base64,"+b64+")") {
		t.Errorf("image chunk not exported as a data-URL:\n%s", md)
	}

	// Import the clean export into a NEW document → types + bytes reconstructed.
	reqB, _ := json.Marshal(map[string]any{"op": "import_md", "scope": "user", "markdown": md})
	out, res = docExec(t, d, ctx, string(reqB))
	if res.IsError {
		t.Fatalf("import_md: %s", res.Text)
	}
	newDoc := out["document_id"].(string)

	// Find the reconstructed chunks by title + assert their type + the image bytes.
	q, _ := docExec(t, d, ctx, `{"op":"query_chunks","scope":"user","document_id":"`+newDoc+`"}`)
	rows, _ := q["chunks"].([]any)
	var mermaidOK, imageID string
	for _, rr := range rows {
		m := rr.(map[string]any)
		if m["title"] == "Flow" && m["type"] == "mermaid" {
			mermaidOK = m["id"].(string)
		}
		if m["title"] == "Shot" && m["type"] == "image" {
			imageID = m["id"].(string)
		}
	}
	if mermaidOK == "" {
		t.Errorf("mermaid chunk not reconstructed as type=mermaid: %v", rows)
	} else {
		gc, _ := docExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+mermaidOK+`"}`)
		if gc["body"] != "graph TD\n  A --> B" {
			t.Errorf("mermaid source not unwrapped: %q", gc["body"])
		}
	}
	if imageID == "" {
		t.Fatalf("image chunk not reconstructed as type=image: %v", rows)
	}
	mt, data, ok, err := d.ReadAsset(ctx, "user", imageID)
	if err != nil || !ok {
		t.Fatalf("reimported ReadAsset: ok=%v err=%v", ok, err)
	}
	if mt != "image/png" || !bytes.Equal(data, rawImg) {
		t.Errorf("reimported image bytes mismatch: mt=%q got %v want %v", mt, data, rawImg)
	}
}

// Hardening: link_chunks must refuse an edge to a non-existent chunk (no
// born-dangling edges).
func TestDocument_LinkChunksValidatesEndpoints(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	root := out["root_chunk_id"].(string)
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+out["document_id"].(string)+`","parent_id":"`+root+`","title":"a","body":""}`)
	a := out["id"].(string)
	// to_id doesn't exist → refuse.
	if _, r := docExec(t, d, ctx, `{"op":"link_chunks","scope":"user","from_id":"`+a+`","to_id":"nope","kind":"promotes"}`); !r.IsError || !strings.Contains(r.Text, "no such chunk") {
		t.Errorf("link to a non-existent chunk should refuse; got %q", r.Text)
	}
	// from_id doesn't exist → refuse.
	if _, r := docExec(t, d, ctx, `{"op":"link_chunks","scope":"user","from_id":"ghost","to_id":"`+a+`","kind":"promotes"}`); !r.IsError {
		t.Errorf("link from a non-existent chunk should refuse; got %q", r.Text)
	}
}

// Hardening: deleting a document's root chunk is refused (would orphan the doc).
func TestDocument_DeleteRootChunkRefused(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	root := out["root_chunk_id"].(string)
	if _, r := docExec(t, d, ctx, `{"op":"delete_chunk","scope":"user","id":"`+root+`"}`); !r.IsError || !strings.Contains(r.Text, "root chunk") {
		t.Errorf("deleting the root chunk should be refused; got %q", r.Text)
	}
	// The document is intact.
	if _, r := docExec(t, d, ctx, `{"op":"get_document","scope":"user","id":"`+out["document_id"].(string)+`"}`); r.IsError {
		t.Errorf("document should survive a refused root-chunk delete")
	}
}

// Hardening: delete_document removes INCOMING cross-document edges too (the
// bidirectional cleanup), so no dangling edge points at a deleted chunk.
func TestDocument_DeleteDocumentCleansIncomingCrossDocEdges(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	// doc1 with chunk A.
	o1, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D1"}`)
	doc1, r1 := o1["document_id"].(string), o1["root_chunk_id"].(string)
	oa, _ := docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+doc1+`","parent_id":"`+r1+`","title":"a","body":""}`)
	a := oa["id"].(string)
	// doc2 with chunk B.
	o2, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D2"}`)
	doc2, r2 := o2["document_id"].(string), o2["root_chunk_id"].(string)
	ob, _ := docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+doc2+`","parent_id":"`+r2+`","title":"b","body":""}`)
	b := ob["id"].(string)
	// B (doc2) → A (doc1): an INCOMING edge into doc1. Both exist → allowed.
	if _, r := docExec(t, d, ctx, `{"op":"link_chunks","scope":"user","from_id":"`+b+`","to_id":"`+a+`","kind":"targets"}`); r.IsError {
		t.Fatalf("cross-doc link: %q", r.Text)
	}
	// Delete doc1. The B→A edge (from_id=B is in doc2, to_id=A is in doc1) must
	// be cleaned by the bidirectional sweep — not left dangling.
	if _, r := docExec(t, d, ctx, `{"op":"delete_document","scope":"user","id":"`+doc1+`"}`); r.IsError {
		t.Fatalf("delete_document: %q", r.Text)
	}
	out, res := docExec(t, d, ctx, `{"op":"query_chunks","scope":"user","sql":"SELECT from_id, to_id FROM chunk_edges"}`)
	if res.IsError {
		t.Fatalf("edge query: %q", res.Text)
	}
	if rows, _ := out["rows"].([]any); len(rows) != 0 {
		t.Errorf("incoming cross-doc edge left dangling after delete_document: %s", res.Text)
	}
}

// Hardening: delete_chunk fails CLOSED when a BFS frontier level exceeds the
// SQL Memory row cap — a truncated enumeration would orphan the unseen
// children's rows under a deleted parent, so we refuse rather than half-delete.
func TestDocument_DeleteChunkRefusesTruncatedSubtree(t *testing.T) {
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// MaxRows:1 → any parent with ≥2 children truncates the frontier query.
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir(), MaxRows: 1})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "doc-agent")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt"})
	d := &Document{Store: s, SqlMem: mgr, Bus: channels.NewBus()}

	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	doc, root := out["document_id"].(string), out["root_chunk_id"].(string)
	// A parent with two children under it → frontier level of 2 > cap of 1.
	op, _ := docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+doc+`","parent_id":"`+root+`","title":"p","body":""}`)
	parent := op["id"].(string)
	for _, name := range []string{"c1", "c2"} {
		docExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+doc+`","parent_id":"`+parent+`","title":"`+name+`","body":""}`)
	}
	// delete_chunk(parent) must refuse (fail closed), not orphan a child.
	if _, r := docExec(t, d, ctx, `{"op":"delete_chunk","scope":"user","id":"`+parent+`"}`); !r.IsError || !strings.Contains(r.Text, "too wide") {
		t.Fatalf("delete_chunk over a truncated subtree should refuse; got err=%v text=%q", r.IsError, r.Text)
	}
	// The parent and both children must still exist (txn rolled back).
	if _, r := docExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+parent+`"}`); r.IsError {
		t.Errorf("parent must survive the refused delete; got %q", r.Text)
	}
}

// TestDocument_DefaultPathWhenOmitted pins fix A (RFC AK): create_document
// WITHOUT a path now defaults to /documents/<title-slug> and registers a dirent,
// so the document is never orphaned from the Path tree (was reachable only by id
// → invisible to every human login). Fail-before: the old handler skipped the
// dirent entirely when path was empty.
func TestDocument_DefaultPathWhenOmitted(t *testing.T) {
	d, ctx, s := documentFixture(t)
	out, res := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"Launch Plan: Q3!"}`)
	if res.IsError {
		t.Fatalf("create_document: %q", res.Text)
	}
	docID, _ := out["document_id"].(string)
	if docID == "" {
		t.Fatalf("no document_id: %s", res.Text)
	}
	if out["path"] != "/documents/Launch-Plan-Q3" {
		t.Fatalf("default path = %v, want /documents/Launch-Plan-Q3", out["path"])
	}
	// The dirent exists (agent scope) — the doc is now in the Path tree.
	if _, derr := s.DirentGet(context.Background(), "tnt", "agent", "doc-agent", "/documents/", "Launch-Plan-Q3"); derr != nil {
		t.Errorf("default-path dirent not registered: %v", derr)
	}
	// Reachable by the defaulted path.
	out, res = docExec(t, d, ctx, `{"op":"get_document","scope":"agent","path":"/documents/Launch-Plan-Q3"}`)
	if res.IsError || out["document_id"] != docID {
		t.Errorf("get_document by default path = %s", res.Text)
	}
}

func TestDocDefaultPathSegment(t *testing.T) {
	cases := []struct{ title, id, want string }{
		{"Launch Plan: Q3!", "d1", "Launch-Plan-Q3"},
		{"simple", "d2", "simple"},
		{"with.dots_and-dashes", "d3", "with.dots_and-dashes"},
		{"!!!", "d_fallback", "d_fallback"}, // no usable chars → doc id
		{"", "d_empty", "d_empty"},          // empty title → doc id
		{"   ", "d_spaces", "d_spaces"},     // only spaces → doc id
	}
	for _, c := range cases {
		if got := docDefaultPathSegment(c.title, c.id); got != c.want {
			t.Errorf("docDefaultPathSegment(%q,%q) = %q, want %q", c.title, c.id, got, c.want)
		}
	}
}

// TestDocument_SetPath pins op=set_path (b): attach a Path-tree name to an
// existing (path-less) document so it becomes browsable, then it's reachable by
// that path. Also: set_path on an unknown id opaquely fails.
func TestDocument_SetPath(t *testing.T) {
	d, ctx, s := documentFixture(t)

	// A document created the OLD way — no path → no dirent (orphaned). We force
	// the path-less case by creating then confirming get_document by id works
	// but the tree has no entry yet at /loomcycle/marketing.
	out, res := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"Launch publications plan"}`)
	if res.IsError {
		t.Fatalf("create_document: %q", res.Text)
	}
	docID, _ := out["document_id"].(string)

	// set_path re-homes it under /loomcycle/marketing.
	out, res = docExec(t, d, ctx, `{"op":"set_path","scope":"agent","id":"`+docID+`","path":"/loomcycle/marketing"}`)
	if res.IsError {
		t.Fatalf("set_path: %q", res.Text)
	}
	if out["path"] != "/loomcycle/marketing" || out["document_id"] != docID {
		t.Fatalf("set_path out = %s", res.Text)
	}
	// The dirent now exists at that path (agent scope).
	if _, derr := s.DirentGet(context.Background(), "tnt", "agent", "doc-agent", "/loomcycle/", "marketing"); derr != nil {
		t.Errorf("set_path dirent not registered: %v", derr)
	}
	// And the document resolves by the new path.
	out, res = docExec(t, d, ctx, `{"op":"get_document","scope":"agent","path":"/loomcycle/marketing"}`)
	if res.IsError || out["document_id"] != docID {
		t.Errorf("get_document by re-homed path = %s", res.Text)
	}

	// set_path on an unknown id fails (no phantom dirent).
	_, res = docExec(t, d, ctx, `{"op":"set_path","scope":"agent","id":"doc_nope","path":"/x/y"}`)
	if !res.IsError {
		t.Errorf("set_path on unknown id should fail")
	}
}

// TestDocument_ChunkStatusBoardRoundTrip exercises the board surface the TeamDef
// op=run walk drives: SetChunkStatus persists a chunk's status (revision-guarded,
// reusing update_chunk's atomic bump) and GetChunkStatus reads it back — the
// durable, resumable walk position. A missing chunk is ok=false on read and an
// error on write (never a phantom).
func TestDocument_ChunkStatusBoardRoundTrip(t *testing.T) {
	d, ctx, _ := documentFixture(t)

	out, res := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"Board"}`)
	if res.IsError {
		t.Fatalf("create_document: %s", res.Text)
	}
	docID, _ := out["document_id"].(string)
	out, res = docExec(t, d, ctx, `{"op":"create_chunk","scope":"agent","document_id":"`+docID+`","title":"task"}`)
	if res.IsError {
		t.Fatalf("create_chunk: %s", res.Text)
	}
	chunkID, _ := out["id"].(string)

	// Fresh chunk: exists, no status yet.
	status, ok, err := d.GetChunkStatus(ctx, "agent", chunkID)
	if err != nil {
		t.Fatalf("GetChunkStatus: %v", err)
	}
	if !ok || status != "" {
		t.Errorf("fresh chunk status = (%q,%v), want (\"\",true)", status, ok)
	}

	// Persist a status, read it back — and confirm the tool's own get_chunk agrees.
	if err := d.SetChunkStatus(ctx, "agent", chunkID, "review"); err != nil {
		t.Fatalf("SetChunkStatus: %v", err)
	}
	status, ok, err = d.GetChunkStatus(ctx, "agent", chunkID)
	if err != nil {
		t.Fatalf("GetChunkStatus: %v", err)
	}
	if !ok || status != "review" {
		t.Errorf("status = (%q,%v), want (review,true)", status, ok)
	}
	got, _ := docExec(t, d, ctx, `{"op":"get_chunk","scope":"agent","id":"`+chunkID+`"}`)
	if got["status"] != "review" {
		t.Errorf("get_chunk status = %v, want review (board write visible to the tool)", got["status"])
	}

	// Advance the status (the transition case).
	if err := d.SetChunkStatus(ctx, "agent", chunkID, "done"); err != nil {
		t.Fatalf("SetChunkStatus: %v", err)
	}
	if status, _, _ = d.GetChunkStatus(ctx, "agent", chunkID); status != "done" {
		t.Errorf("status = %q, want done", status)
	}

	// Unknown chunk: ok=false on read, error on write (no phantom).
	if _, ok, err := d.GetChunkStatus(ctx, "agent", "nope"); err != nil || ok {
		t.Errorf("GetChunkStatus(nope) = (ok=%v,err=%v), want (false,nil)", ok, err)
	}
	if err := d.SetChunkStatus(ctx, "agent", "nope", "x"); err == nil || !strings.Contains(err.Error(), "no such chunk") {
		t.Errorf("SetChunkStatus(nope) err = %v, want 'no such chunk'", err)
	}
}

// TestDocument_CreateChunkAfterID covers RFC BP: create_chunk with after_id
// inserts the new chunk immediately after the given sibling (insert-and-shift),
// so sibling order is A, NEW, B — not a tie.
func TestDocument_CreateChunkAfterID(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"Doc"}`)
	docID, root := out["document_id"].(string), out["root_chunk_id"].(string)
	// Three children A, B, C (appended → positions 0,1,2).
	mk := func(title string) string {
		o, r := docExec(t, d, ctx, `{"op":"create_chunk","scope":"agent","document_id":"`+docID+`","parent_id":"`+root+`","title":"`+title+`"}`)
		if r.IsError {
			t.Fatalf("create %s: %s", title, r.Text)
		}
		return o["id"].(string)
	}
	a := mk("A")
	mk("B")
	mk("C")

	// Insert NEW immediately after A.
	out, res := docExec(t, d, ctx, `{"op":"create_chunk","scope":"agent","document_id":"`+docID+`","after_id":"`+a+`","title":"NEW"}`)
	if res.IsError {
		t.Fatalf("create after_id: %s", res.Text)
	}
	if out["parent_id"] != root {
		t.Errorf("after_id chunk should inherit A's parent (root): %s", res.Text)
	}

	// Order via query_chunks (children of root, by position). Expect A,NEW,B,C.
	q, _ := docExec(t, d, ctx, `{"op":"query_chunks","scope":"agent","document_id":"`+docID+`","parent_id":"`+root+`"}`)
	rows, _ := q["chunks"].([]any)
	var titles []string
	for _, rr := range rows {
		titles = append(titles, rr.(map[string]any)["title"].(string))
	}
	got := strings.Join(titles, ",")
	if got != "A,NEW,B,C" {
		t.Errorf("sibling order = %q, want A,NEW,B,C", got)
	}

	// after_id to a missing chunk errors; cross-doc after_id errors.
	if _, r := docExec(t, d, ctx, `{"op":"create_chunk","scope":"agent","document_id":"`+docID+`","after_id":"nope","title":"X"}`); !r.IsError || !strings.Contains(r.Text, "no such after_id") {
		t.Errorf("missing after_id should error: %s", r.Text)
	}
}

// TestDocument_ReorderChunk covers RFC BP: reorder_chunk up/down moves a chunk
// within its level, boundaries are no-ops, and it self-heals tied positions.
func TestDocument_ReorderChunk(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"Doc"}`)
	docID, root := out["document_id"].(string), out["root_chunk_id"].(string)
	mk := func(title string) string {
		o, _ := docExec(t, d, ctx, `{"op":"create_chunk","scope":"agent","document_id":"`+docID+`","parent_id":"`+root+`","title":"`+title+`"}`)
		return o["id"].(string)
	}
	a, b, c := mk("A"), mk("B"), mk("C")
	_ = a
	_ = c
	order := func() string {
		q, _ := docExec(t, d, ctx, `{"op":"query_chunks","scope":"agent","document_id":"`+docID+`","parent_id":"`+root+`"}`)
		rows, _ := q["chunks"].([]any)
		var ts []string
		for _, rr := range rows {
			ts = append(ts, rr.(map[string]any)["title"].(string))
		}
		return strings.Join(ts, ",")
	}

	// Move B up → B,A,C.
	if _, r := docExec(t, d, ctx, `{"op":"reorder_chunk","scope":"agent","id":"`+b+`","direction":"up"}`); r.IsError {
		t.Fatalf("reorder up: %s", r.Text)
	}
	if o := order(); o != "B,A,C" {
		t.Errorf("after B up = %q, want B,A,C", o)
	}
	// Move B down twice → A,C,B (down once → A,B,C; down again → A,C,B).
	docExec(t, d, ctx, `{"op":"reorder_chunk","scope":"agent","id":"`+b+`","direction":"down"}`)
	docExec(t, d, ctx, `{"op":"reorder_chunk","scope":"agent","id":"`+b+`","direction":"down"}`)
	if o := order(); o != "A,C,B" {
		t.Errorf("after B down x2 = %q, want A,C,B", o)
	}
	// B is now last → down is a no-op success (reordered:false).
	out, res := docExec(t, d, ctx, `{"op":"reorder_chunk","scope":"agent","id":"`+b+`","direction":"down"}`)
	if res.IsError || out["reordered"] != false {
		t.Errorf("boundary down should be a no-op success: %s", res.Text)
	}
	if o := order(); o != "A,C,B" {
		t.Errorf("boundary down changed order: %q", o)
	}
	// Bad direction errors.
	if _, r := docExec(t, d, ctx, `{"op":"reorder_chunk","scope":"agent","id":"`+b+`","direction":"sideways"}`); !r.IsError {
		t.Errorf("bad direction should error")
	}
}

// TestDocument_ImageAssetRoundTrip covers RFC BO P1: set_asset stores an image
// chunk's bytes in the chunk_assets BYTEA/BLOB table, marks the chunk type=image,
// surfaces an asset indicator on get_chunk, ReadAsset returns the exact bytes,
// scope isolation holds, and delete_chunk drops the asset.
func TestDocument_ImageAssetRoundTrip(t *testing.T) {
	d, ctx, _ := documentFixture(t)

	out, res := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"Figures"}`)
	if res.IsError {
		t.Fatalf("create_document: %s", res.Text)
	}
	docID := out["document_id"].(string)
	out, res = docExec(t, d, ctx, `{"op":"create_chunk","scope":"agent","document_id":"`+docID+`","title":"diagram.png"}`)
	if res.IsError {
		t.Fatalf("create_chunk: %s", res.Text)
	}
	chunkID := out["id"].(string)

	// Arbitrary bytes (incl. a PNG magic prefix + non-UTF-8) — the tool validates
	// media_type + base64 + size, not the pixel format; non-UTF-8 exercises the
	// BLOB path (a JSON store would mangle these bytes).
	rawImg := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0xff, 0xfe, 0x00, 0x01, 0x02}
	b64 := base64.StdEncoding.EncodeToString(rawImg)
	out, res = docExec(t, d, ctx, `{"op":"set_asset","scope":"agent","id":"`+chunkID+`","media_type":"image/png","data":"`+b64+`","filename":"diagram.png"}`)
	if res.IsError {
		t.Fatalf("set_asset: %s", res.Text)
	}
	if out["type"] != "image" {
		t.Errorf("set_asset did not mark type=image: %s", res.Text)
	}
	asset, _ := out["asset"].(map[string]any)
	if asset["media_type"] != "image/png" || int(asset["size"].(float64)) != len(rawImg) {
		t.Errorf("asset indicator = %v (want media_type=image/png size=%d)", out["asset"], len(rawImg))
	}

	// get_asset returns metadata only.
	out, res = docExec(t, d, ctx, `{"op":"get_asset","scope":"agent","id":"`+chunkID+`"}`)
	if res.IsError || out["media_type"] != "image/png" || int(out["size"].(float64)) != len(rawImg) {
		t.Errorf("get_asset = %s", res.Text)
	}

	// ReadAsset (the serving path) returns the EXACT bytes.
	mt, data, ok, err := d.ReadAsset(ctx, "agent", chunkID)
	if err != nil || !ok {
		t.Fatalf("ReadAsset: ok=%v err=%v", ok, err)
	}
	if mt != "image/png" || !bytes.Equal(data, rawImg) {
		t.Errorf("ReadAsset bytes mismatch: mt=%q got %v want %v", mt, data, rawImg)
	}

	// Scope isolation: the SAME chunk id under the USER scope has no asset.
	if _, _, ok, _ := d.ReadAsset(ctx, "user", chunkID); ok {
		t.Errorf("ReadAsset(user) unexpectedly found an agent-scope asset (scope isolation broken)")
	}

	// delete_chunk drops the asset row too.
	if _, dres := docExec(t, d, withHardRemoval(ctx), `{"op":"delete_chunk","scope":"agent","id":"`+chunkID+`"}`); dres.IsError {
		t.Fatalf("delete_chunk: %s", dres.Text)
	}
	if _, _, ok, _ := d.ReadAsset(ctx, "agent", chunkID); ok {
		t.Errorf("asset survived delete_chunk")
	}
}

// TestDocument_SetAssetValidation covers set_asset's guards (RFC BO): media_type
// whitelist, base64 validity, the size cap, and a missing chunk.
func TestDocument_SetAssetValidation(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	d.MaxAssetBytes = 16 // tiny cap for the over-cap case
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"V"}`)
	docID := out["document_id"].(string)
	out, _ = docExec(t, d, ctx, `{"op":"create_chunk","scope":"agent","document_id":"`+docID+`","title":"x"}`)
	chunkID := out["id"].(string)
	okData := base64.StdEncoding.EncodeToString([]byte("tiny"))

	if _, res := docExec(t, d, ctx, `{"op":"set_asset","scope":"agent","id":"`+chunkID+`","media_type":"text/html","data":"`+okData+`"}`); !res.IsError || !strings.Contains(res.Text, "unsupported media_type") {
		t.Errorf("text/html should be rejected: %s", res.Text)
	}
	if _, res := docExec(t, d, ctx, `{"op":"set_asset","scope":"agent","id":"`+chunkID+`","media_type":"image/png","data":"!!!not base64!!!"}`); !res.IsError {
		t.Errorf("invalid base64 should be rejected")
	}
	big := base64.StdEncoding.EncodeToString(make([]byte, 17)) // 17 > 16-byte cap
	if _, res := docExec(t, d, ctx, `{"op":"set_asset","scope":"agent","id":"`+chunkID+`","media_type":"image/png","data":"`+big+`"}`); !res.IsError || !strings.Contains(res.Text, "exceeds") {
		t.Errorf("over-cap should be rejected: %s", res.Text)
	}
	if _, res := docExec(t, d, ctx, `{"op":"set_asset","scope":"agent","id":"nope","media_type":"image/png","data":"`+okData+`"}`); !res.IsError || !strings.Contains(res.Text, "no such chunk") {
		t.Errorf("missing chunk should be rejected: %s", res.Text)
	}
}

// TestDocument_GetEdges covers RFC BN P4: get_edges returns every edge touching
// a document (outgoing + incoming, incl. cross-document), enriched with each
// endpoint's title/type/status/document_id in one call.
func TestDocument_GetEdges(t *testing.T) {
	d, ctx, _ := documentFixture(t)

	out, res := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"Doc One"}`)
	if res.IsError {
		t.Fatalf("create doc1: %q", res.Text)
	}
	doc1, root1 := out["document_id"].(string), out["root_chunk_id"].(string)
	out, res = docExec(t, d, ctx, `{"op":"create_chunk","scope":"agent","document_id":"`+doc1+`","parent_id":"`+root1+`","title":"Bee"}`)
	if res.IsError {
		t.Fatalf("create B: %q", res.Text)
	}
	bee := out["id"].(string)

	out, res = docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"Doc Two"}`)
	if res.IsError {
		t.Fatalf("create doc2: %q", res.Text)
	}
	doc2, root2 := out["document_id"].(string), out["root_chunk_id"].(string)

	// root1→Bee (same-doc), root1→root2 (cross-doc).
	for _, l := range []string{
		`{"op":"link_chunks","scope":"agent","from_id":"` + root1 + `","to_id":"` + bee + `","kind":"has"}`,
		`{"op":"link_chunks","scope":"agent","from_id":"` + root1 + `","to_id":"` + root2 + `","kind":"xref"}`,
	} {
		if _, r := docExec(t, d, ctx, l); r.IsError {
			t.Fatalf("link: %q", r.Text)
		}
	}

	// doc1: both edges touch it (both from root1).
	out, res = docExec(t, d, ctx, `{"op":"get_edges","scope":"agent","document_id":"`+doc1+`"}`)
	if res.IsError {
		t.Fatalf("get_edges doc1: %q", res.Text)
	}
	edges, _ := out["edges"].([]any)
	if len(edges) != 2 {
		t.Fatalf("doc1 edges = %d, want 2: %s", len(edges), res.Text)
	}
	var xref map[string]any
	for _, e := range edges {
		m := e.(map[string]any)
		if m["kind"] == "xref" {
			xref = m
		}
	}
	if xref == nil {
		t.Fatalf("no xref edge: %s", res.Text)
	}
	// The cross-doc edge is enriched with the FAR endpoint's title + document_id.
	if xref["to_title"] != "Doc Two" || xref["to_document_id"] != doc2 || xref["from_title"] != "Doc One" {
		t.Errorf("xref enrichment = %v", xref)
	}

	// doc2: only the incoming cross-doc edge touches it (to_id = root2).
	out, res = docExec(t, d, ctx, `{"op":"get_edges","scope":"agent","document_id":"`+doc2+`"}`)
	if res.IsError {
		t.Fatalf("get_edges doc2: %q", res.Text)
	}
	edges, _ = out["edges"].([]any)
	if len(edges) != 1 {
		t.Fatalf("doc2 edges = %d, want 1: %s", len(edges), res.Text)
	}
	if m := edges[0].(map[string]any); m["from_document_id"] != doc1 || m["kind"] != "xref" {
		t.Errorf("doc2 incoming edge = %v", m)
	}

	// Missing document_id is an error, not a panic.
	if _, r := docExec(t, d, ctx, `{"op":"get_edges","scope":"agent"}`); !r.IsError {
		t.Errorf("get_edges without document_id should error")
	}
}

// TestDocument_ColorMetadataAndSummary covers RFC BN P3: get_document surfaces
// the ROOT chunk's type/status + the per-document color settings, and
// documents_summary returns the same for a set of ids or a Path subtree in one
// call (so the Path tree can color rows without an N+1 of get_document).
func TestDocument_ColorMetadataAndSummary(t *testing.T) {
	d, ctx, _ := documentFixture(t)

	out, res := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"RFC One","path":"/docs/rfc-one"}`)
	if res.IsError {
		t.Fatalf("create doc1: %q", res.Text)
	}
	doc1, root1 := out["document_id"].(string), out["root_chunk_id"].(string)

	out, res = docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"RFC Two","path":"/docs/rfc-two"}`)
	if res.IsError {
		t.Fatalf("create doc2: %q", res.Text)
	}
	doc2, root2 := out["document_id"].(string), out["root_chunk_id"].(string)

	// doc1: kind/state + color settings on its ROOT chunk (revision 1).
	scheme := `{"doc.rfc.done":"#123456","chunk.done":"#654321"}`
	_, res = docExec(t, d, ctx, `{"op":"update_chunk","scope":"agent","id":"`+root1+`","revision":1,"type":"rfc","status":"done","fields":{"color_enabled":true,"color_scheme":`+scheme+`}}`)
	if res.IsError {
		t.Fatalf("update root1: %q", res.Text)
	}
	// doc2: a kind/state but NO color settings (disabled by default).
	_, res = docExec(t, d, ctx, `{"op":"update_chunk","scope":"agent","id":"`+root2+`","revision":1,"type":"rfc","status":"draft"}`)
	if res.IsError {
		t.Fatalf("update root2: %q", res.Text)
	}

	// get_document surfaces the root's type/status + color settings (the
	// palette on the app surface only; document_color_scheme_test.go).
	out, res = docExec(t, d, WithDocumentColorSchemes(ctx), `{"op":"get_document","scope":"agent","id":"`+doc1+`"}`)
	if res.IsError {
		t.Fatalf("get_document: %q", res.Text)
	}
	if out["type"] != "rfc" || out["status"] != "done" {
		t.Errorf("get_document type/status = %s", res.Text)
	}
	if out["color_enabled"] != true {
		t.Errorf("get_document color_enabled = %v, want true", out["color_enabled"])
	}
	if cs, _ := out["color_scheme"].(map[string]any); cs["doc.rfc.done"] != "#123456" {
		t.Errorf("get_document color_scheme = %v", out["color_scheme"])
	}

	// A color-less document: color_enabled=false and no color_scheme key.
	out, res = docExec(t, d, ctx, `{"op":"get_document","scope":"agent","id":"`+doc2+`"}`)
	if res.IsError {
		t.Fatalf("get_document doc2: %q", res.Text)
	}
	if out["color_enabled"] != false {
		t.Errorf("doc2 color_enabled = %v, want false", out["color_enabled"])
	}
	if _, has := out["color_scheme"]; has {
		t.Errorf("doc2 should have no color_scheme: %s", res.Text)
	}

	// documents_summary by explicit ids: both docs, type/status + color flags.
	out, res = docExec(t, d, ctx, `{"op":"documents_summary","scope":"agent","document_ids":["`+doc1+`","`+doc2+`"]}`)
	if res.IsError {
		t.Fatalf("documents_summary ids: %q", res.Text)
	}
	docs, _ := out["documents"].([]any)
	if len(docs) != 2 {
		t.Fatalf("documents_summary = %d docs, want 2: %s", len(docs), res.Text)
	}
	byID := map[string]map[string]any{}
	for _, dd := range docs {
		m := dd.(map[string]any)
		byID[m["document_id"].(string)] = m
	}
	if byID[doc1]["type"] != "rfc" || byID[doc1]["status"] != "done" || byID[doc1]["color_enabled"] != true {
		t.Errorf("summary doc1 = %v", byID[doc1])
	}
	if byID[doc2]["color_enabled"] != false {
		t.Errorf("summary doc2 color_enabled = %v, want false", byID[doc2]["color_enabled"])
	}

	// documents_summary by under_path resolves the same set via the Path tree.
	out, res = docExec(t, d, ctx, `{"op":"documents_summary","scope":"agent","under_path":"/docs"}`)
	if res.IsError {
		t.Fatalf("documents_summary under_path: %q", res.Text)
	}
	if docs, _ := out["documents"].([]any); len(docs) != 2 {
		t.Errorf("under_path summary = %d docs, want 2: %s", len(docs), res.Text)
	}

	// An unknown id is silently skipped (opaque), not an error.
	out, res = docExec(t, d, ctx, `{"op":"documents_summary","scope":"agent","document_ids":["`+doc1+`","nope"]}`)
	if res.IsError {
		t.Fatalf("documents_summary unknown: %q", res.Text)
	}
	if docs, _ := out["documents"].([]any); len(docs) != 1 {
		t.Errorf("unknown id should be skipped: %s", res.Text)
	}
}

// faultyBodyStore fails chunk-body reads with a STORE FAULT (not a not-found)
// while armed, and records every chunk-body write so a test can prove nothing
// was persisted. Wrapping the real store keeps every other op honest.
type faultyBodyStore struct {
	store.Store
	armed bool
	sets  []string
}

func (f *faultyBodyStore) MemoryGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryEntry, error) {
	if f.armed && strings.HasPrefix(key, "doc.chunk:") {
		return store.MemoryEntry{}, errors.New("connection reset by peer")
	}
	return f.Store.MemoryGet(ctx, tenantID, scope, scopeID, key)
}

func (f *faultyBodyStore) MemorySet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string, value json.RawMessage, ttl time.Duration) error {
	if strings.HasPrefix(key, "doc.chunk:") {
		f.sets = append(f.sets, string(value))
	}
	return f.Store.MemorySet(ctx, tenantID, scope, scopeID, key, value, ttl)
}

func faultyDocFixture(t *testing.T) (*Document, *faultyBodyStore, context.Context) {
	t.Helper()
	base, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = base.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	fs := &faultyBodyStore{Store: base}
	ctx := tools.WithRunIdentity(
		tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "doc-agent"),
		tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt"})
	return &Document{Store: fs, SqlMem: mgr, Bus: channels.NewBus()}, fs, ctx
}

// seedChunk creates a document + one chunk carrying body, with the store healthy.
// Returns the chunk id, its document id, and its current revision — update_chunk
// requires the revision for optimistic concurrency, and omitting it makes an
// update fail at that gate rather than at the behaviour under test.
func seedChunk(t *testing.T, d *Document, ctx context.Context, body string) (cid, docID string, rev int) {
	t.Helper()
	out, res := docExec(t, d, ctx, `{"op":"create_document","scope":"agent","title":"D"}`)
	if res.IsError {
		t.Fatalf("create_document: %s", res.Text)
	}
	docID = out["document_id"].(string)
	root := out["root_chunk_id"].(string)
	out, res = docExec(t, d, ctx, `{"op":"create_chunk","scope":"agent","document_id":"`+docID+`","parent_id":"`+root+`","title":"c","body":"`+body+`"}`)
	if res.IsError {
		t.Fatalf("create_chunk: %s", res.Text)
	}
	revf, ok := out["revision"].(float64)
	if !ok {
		t.Fatalf("create_chunk returned no revision: %s", res.Text)
	}
	return out["id"].(string), docID, int(revf)
}

// TestUpdateChunk_StoreFaultDoesNotBlankBody: a fields-only update_chunk must
// REFUSE when the stored body cannot be read, rather than writing an empty body
// back over it. This is the destructive half of the v1.33.0 tenant regression —
// a fields-only colour-scheme write, on a chunk whose body had become
// unreadable, blanked a document root in production.
//
// Fails on the pre-fix code: readBody returned a zero chunkBody on any error and
// writeBody persisted it, because writeBody rewrites body AND fields together.
func TestUpdateChunk_StoreFaultDoesNotBlankBody(t *testing.T) {
	d, fs, ctx := faultyDocFixture(t)
	cid, _, rev := seedChunk(t, d, ctx, "KEEP-ME")

	fs.armed, fs.sets = true, nil
	_, res := docExec(t, d, ctx, `{"op":"update_chunk","scope":"agent","id":"`+cid+`","revision":`+strconv.Itoa(rev)+`,"fields":{"color_scheme":{"a":1}}}`)
	if !res.IsError {
		t.Errorf("update_chunk succeeded despite an unreadable body; want a refusal")
	}
	if len(fs.sets) != 0 {
		t.Errorf("update_chunk persisted a body after a failed read: %q", fs.sets)
	}

	// The original body must be intact once the store recovers.
	fs.armed = false
	out, res := docExec(t, d, ctx, `{"op":"get_chunk","scope":"agent","id":"`+cid+`"}`)
	if res.IsError || out["body"] != "KEEP-ME" {
		t.Errorf("body = %v, want KEEP-ME (res=%s)", out["body"], res.Text)
	}
}

// TestUpdateChunk_FullWriteSkipsBodyRead: when the caller supplies BOTH body and
// fields there is nothing to preserve, so update_chunk must not read the stored
// body at all — a read fault cannot block a complete write.
//
// The op still reports an error here, because the trailing get_chunk that renders
// the response reads the body too. The property under test is that the WRITE
// landed with the full new content, which fs.sets proves.
func TestUpdateChunk_FullWriteSkipsBodyRead(t *testing.T) {
	d, fs, ctx := faultyDocFixture(t)
	cid, _, rev := seedChunk(t, d, ctx, "OLD")

	fs.armed, fs.sets = true, nil
	docExec(t, d, ctx, `{"op":"update_chunk","scope":"agent","id":"`+cid+`","revision":`+strconv.Itoa(rev)+`,"body":"NEW","fields":{"a":1}}`)
	if len(fs.sets) != 1 || !strings.Contains(fs.sets[0], "NEW") {
		t.Fatalf("full write was blocked by a body-read fault; sets = %q", fs.sets)
	}

	fs.armed = false
	out, res := docExec(t, d, ctx, `{"op":"get_chunk","scope":"agent","id":"`+cid+`"}`)
	if res.IsError || out["body"] != "NEW" {
		t.Errorf("body = %v, want NEW (res=%s)", out["body"], res.Text)
	}
}

// TestExportMd_StoreFaultFailsLoudly: export_md must not render a document as
// headings with silently-empty bodies when the body reads fault — that output is
// indistinguishable from a document that genuinely has no bodies, and is exactly
// how the v1.33.0 tenant regression passed as a clean full export.
func TestExportMd_StoreFaultFailsLoudly(t *testing.T) {
	d, fs, ctx := faultyDocFixture(t)
	_, docID, _ := seedChunk(t, d, ctx, "CONTENT")

	fs.armed = true
	_, res := docExec(t, d, ctx, `{"op":"export_md","scope":"agent","document_id":"`+docID+`"}`)
	if !res.IsError {
		t.Errorf("export_md rendered a document with unreadable bodies instead of failing: %s", res.Text)
	}
	if strings.Contains(res.Text, "CONTENT") {
		t.Errorf("export leaked partial content: %s", res.Text)
	}
}

// TestDocument_TenantScopeRequiresBothGrants is the gate.
//
// A document write touches BOTH planes — chunk structure in SQL Memory, chunk
// bodies in k/v Memory — so both grants are required. Half a grant would let an
// agent reach half a tenant store, and a document with structure and no text is
// the exact shape this store has already been broken into once.
//
// Asserted rather than assumed because this path had NO grant check at all when
// the tenant scope was first written: documentFixture stamps no policy, and the
// round-trip test passed anyway. A test that passes without the grant IS the proof
// the grant is not required.
func TestDocument_TenantScopeRequiresBothGrants(t *testing.T) {
	tenantOnly := []string{"agent", "user", "tenant"}
	withoutTenant := []string{"agent", "user"}

	cases := []struct {
		name       string
		mem, sql   []string
		wantAllow  bool
		wantNaming []string
	}{
		{
			name: "neither grant", mem: withoutTenant, sql: withoutTenant,
			wantNaming: []string{"memory_scopes: [tenant]", "sql_scopes: [tenant]"},
		},
		{
			name: "memory only", mem: tenantOnly, sql: withoutTenant,
			wantNaming: []string{"sql_scopes: [tenant]"},
		},
		{
			name: "sql only", mem: withoutTenant, sql: tenantOnly,
			wantNaming: []string{"memory_scopes: [tenant]"},
		},
		{
			name: "both grants", mem: tenantOnly, sql: tenantOnly, wantAllow: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, ctx, _ := documentFixture(t)
			ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Memory = tools.MemoryPolicyValue{AllowedScopes: c.mem} })
			ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: c.sql} })

			_, r := docExec(t, d, ctx, `{"op":"create_document","scope":"tenant","title":"x"}`)
			if c.wantAllow {
				if r.IsError {
					t.Fatalf("both grants present, must be allowed: %s", r.Text)
				}
				return
			}
			if !r.IsError {
				t.Fatal("a partial or absent grant must NOT reach the tenant scope")
			}
			for _, want := range c.wantNaming {
				if !strings.Contains(r.Text, want) {
					t.Errorf("the refusal must name the missing grant %q: %q", want, r.Text)
				}
			}
		})
	}
}

// TestDocument_TenantGateLeavesOtherScopesAlone: agent and user have been ungated
// on this path since the tool shipped, and retrofitting a grant onto them would
// break every existing agent that holds Document without declaring scopes. That is
// a separate, breaking change; this pins that the new check did not smuggle it in.
func TestDocument_TenantGateLeavesOtherScopesAlone(t *testing.T) {
	d, ctx, _ := documentFixture(t) // no policies stamped at all
	for _, scope := range []string{"user", "agent"} {
		if _, r := docExec(t, d, ctx, `{"op":"create_document","scope":"`+scope+`","title":"ok"}`); r.IsError {
			t.Errorf("scope=%s must be unaffected by the tenant gate: %s", scope, r.Text)
		}
	}
}
