package erasure_test

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// Erasing a subject clears what they asked for from the generated pictures in
// the tenant's shared documents, and keeps the pictures and what made them. A
// scope whose pictures predate the record is no error.
func TestService_ErasureClearsAPicturesRequest(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	ctx, dp := context.Background(), mgr.DocPlane()
	exec := func(key sqlmem.ScopeKey, q string, args ...any) {
		t.Helper()
		if _, err := dp.Exec(ctx, key, q, args, 0); err != nil {
			t.Fatal(err)
		}
	}
	tenant := sqlmem.ScopeKey{Tenant: "acme", Scope: "tenant", ScopeID: "acme"}
	other := sqlmem.ScopeKey{Tenant: "evil", Scope: "tenant", ScopeID: "evil"}
	for _, k := range []sqlmem.ScopeKey{tenant, other} {
		exec(k, `CREATE TABLE chunk_assets (chunk_id TEXT PRIMARY KEY, generated TEXT, generated_input TEXT, generated_by TEXT)`)
		for _, who := range []string{"alice", "bob"} {
			exec(k, `INSERT INTO chunk_assets VALUES (?, '{"profile":"photo"}', '{"prompt":"x"}', ?)`, who+"-pic", who)
		}
	}
	exec(sqlmem.ScopeKey{Tenant: "acme", Scope: "agent", ScopeID: "old"}, `CREATE TABLE chunk_assets (chunk_id TEXT)`)
	s := &erasure.Service{Store: st, SqlMem: mgr}

	for _, req := range []erasure.ExecuteRequest{{Tenant: "acme", Subject: "alice", DryRun: true}, {Tenant: "acme", Subject: "alice", Confirm: "alice"}} {
		res, err := s.Execute(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if res.Deleted["document_picture_requests"] != 1 || len(res.Errors) != 0 {
			t.Errorf("dry run %v: %d requests, errors %v, want 1", req.DryRun, res.Deleted["document_picture_requests"], res.Errors)
		}
	}
	count := func(k sqlmem.ScopeKey, where string) int64 {
		r, err := dp.Query(ctx, k, `SELECT COUNT(*) FROM chunk_assets WHERE `+where, nil)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := r.Rows[0][0].(int64)
		return n
	}
	if count(tenant, `generated IS NOT NULL`) != 2 || count(tenant, `generated_input IS NOT NULL`) != 1 || count(tenant, `generated_by = 'bob'`) != 1 || count(tenant, `generated_by = 'alice'`) != 0 {
		t.Error("alice's request is still there, or something else went")
	}
	if count(other, `generated_input IS NOT NULL`) != 2 {
		t.Error("another tenant's pictures were changed")
	}
}
