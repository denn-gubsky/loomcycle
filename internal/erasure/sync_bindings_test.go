package erasure_test

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// A document's sync binding (RFC IC 3.2) records the subject a sync acts as.
// Erasing that subject keeps the binding and clears its identity, in the
// tenant's tenant, agent and other users' scopes: the report and a dry run
// count the rows, the erasure clears subject and its token handles and keeps
// the agent, and a binding of the same name made in another tenant, another
// subject's binding and another tenant's scopes are untouched.
func TestService_ErasureClearsTheSubjectFromSyncBindings(t *testing.T) {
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
	ctx := context.Background()
	dp := mgr.DocPlane()
	type row struct{ tenant, subject string }
	mk := func(key sqlmem.ScopeKey, rows ...row) {
		t.Helper()
		if _, err := dp.Exec(ctx, key, `CREATE TABLE document_sync_bindings (document_id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL, subject TEXT NOT NULL, subject_class TEXT, subject_token TEXT, agent TEXT)`, nil, 0); err != nil {
			t.Fatal(err)
		}
		for i, r := range rows {
			if _, err := dp.Exec(ctx, key, `INSERT INTO document_sync_bindings (document_id, tenant_id, subject, subject_class, subject_token, agent)
				VALUES (?, ?, ?, 'user', 'tok-1', 'syncer')`, []any{key.ScopeID + string(rune('a'+i)), r.tenant, r.subject}, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	tenant := sqlmem.ScopeKey{Tenant: "acme", Scope: "tenant", ScopeID: "acme"}
	agent := sqlmem.ScopeKey{Tenant: "acme", Scope: "agent", ScopeID: "writer"}
	bobs := sqlmem.ScopeKey{Tenant: "acme", Scope: "user", ScopeID: "bob"}
	other := sqlmem.ScopeKey{Tenant: "evil", Scope: "tenant", ScopeID: "evil"}
	// An admin of another tenant called alice bound one of acme's documents:
	// a different person, kept.
	mk(tenant, row{"acme", "alice"}, row{"acme", "bob"}, row{"evil", "alice"})
	mk(agent, row{"acme", "alice"})
	mk(bobs, row{"acme", "alice"}, row{"acme", "bob"})
	mk(other, row{"evil", "alice"})
	// A scope that predates sync bindings.
	if _, err := dp.Exec(ctx, sqlmem.ScopeKey{Tenant: "acme", Scope: "agent", ScopeID: "old"}, `CREATE TABLE chunks (id TEXT)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	s := &erasure.Service{Store: st, SqlMem: mgr}
	const plane = "document_sync_binding_subjects"

	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := rep.Tier1.Counts[plane]; !ok || n != 3 {
		t.Errorf("report counts %d sync bindings (present %v), want 3 (errors %v)", n, ok, rep.Errors)
	}
	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Deleted[plane] != 3 {
		t.Errorf("dry run counts %d sync bindings, want 3 (errors %v)", dry.Deleted[plane], dry.Errors)
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted[plane] != 3 || len(res.Errors) != 0 {
		t.Errorf("erasure cleared %d sync bindings (errors %v), want 3", res.Deleted[plane], res.Errors)
	}
	if res.Retained[plane] == "" {
		t.Error("the erasure does not say the bindings' remote copies are out of its reach")
	}
	count := func(key sqlmem.ScopeKey, where string, args ...any) int {
		t.Helper()
		r, err := dp.Query(ctx, key, `SELECT COUNT(*) FROM document_sync_bindings WHERE `+where, args)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := r.Rows[0][0].(int64)
		return int(n)
	}
	named := "tenant_id = 'acme' AND subject = ?"
	if count(tenant, named, "alice") != 0 || count(agent, named, "alice") != 0 || count(bobs, named, "alice") != 0 {
		t.Error("the subject's name is still on a sync binding")
	}
	if count(tenant, "subject = '' AND subject_class IS NULL AND subject_token IS NULL AND agent = 'syncer'") != 1 ||
		count(agent, "subject = '' AND subject_class IS NULL AND subject_token IS NULL AND agent = 'syncer'") != 1 {
		t.Error("an erased binding kept its token handles, lost its agent, or was deleted")
	}
	if count(tenant, named, "bob") != 1 || count(bobs, named, "bob") != 1 || count(tenant, "tenant_id = 'evil' AND subject = 'alice'") != 1 {
		t.Error("another subject's binding was changed")
	}
	if count(other, "subject = 'alice'") != 1 {
		t.Error("another tenant's bindings were changed")
	}
}
