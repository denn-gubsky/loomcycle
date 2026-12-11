package sqlmem

import (
	"context"
	"os"
	"testing"
	"time"
)

// gc_keep_test.go — SQL Memory GC leaves the tenant scope and every scope that
// holds documents alone (F-8, ruling R10): the GC drops a scope whole, so
// dropping one with a document plane removed the owner's documents, and the
// tenant scope is what every user and agent of the tenant shares. Only a scope
// that holds SQL tables alone is dropped.

// gcKeepFixture is three idle scopes: a user scope with documents, the tenant
// scope with SQL tables only, and a user scope with SQL tables only.
type gcKeepFixture struct {
	withDocs, tenant, sqlOnly ScopeKey
}

func newGCKeepFixture(t *testing.T, m *Manager) gcKeepFixture {
	t.Helper()
	ctx := context.Background()
	f := gcKeepFixture{
		withDocs: userKey("t1", "alice"),
		tenant:   ScopeKey{Tenant: "t1", Scope: "tenant", ScopeID: "t1"},
		sqlOnly:  userKey("t1", "bob"),
	}
	// Statements both tiers take: no bind parameters, no BLOB.
	for _, k := range []ScopeKey{f.withDocs, f.tenant, f.sqlOnly} {
		for _, stmt := range []string{`CREATE TABLE t (x TEXT)`, `INSERT INTO t VALUES ('row')`} {
			if _, err := m.Exec(ctx, k, stmt, nil, 0); err != nil {
				t.Fatalf("%s/%s: %s: %v", k.Scope, k.ScopeID, stmt, err)
			}
		}
	}
	if _, err := m.DocPlane().Exec(ctx, f.withDocs, `CREATE TABLE chunks (id TEXT PRIMARY KEY, title TEXT)`, nil, 0); err != nil {
		t.Fatalf("doc plane create: %v", err)
	}
	if _, err := m.DocPlane().Exec(ctx, f.withDocs, `INSERT INTO chunks (id, title) VALUES ('c1', 'kept')`, nil, 0); err != nil {
		t.Fatalf("doc plane insert: %v", err)
	}
	return f
}

// backdate sets every file of the sqlite scope to old.
func backdateSqliteScope(t *testing.T, m *Manager, key ScopeKey, old time.Time) {
	t.Helper()
	agent, doc := planePaths(t, m, key)
	for _, p := range []string{agent, doc} {
		if err := os.Chtimes(p, old, old); err != nil && !os.IsNotExist(err) {
			t.Fatalf("chtimes %s: %v", p, err)
		}
	}
}

func (f gcKeepFixture) assertSqlite(t *testing.T, m *Manager, dropped int) {
	t.Helper()
	if dropped != 1 {
		t.Errorf("dropped = %d, want 1 (only the SQL-only user scope)", dropped)
	}
	agent, doc := planePaths(t, m, f.withDocs)
	if !fileExists(agent) || !fileExists(doc) {
		t.Errorf("the user scope with documents lost a file (agent %v, doc %v)", fileExists(agent), fileExists(doc))
	}
	if agent, _ := planePaths(t, m, f.tenant); !fileExists(agent) {
		t.Error("the tenant scope was dropped")
	}
	if agent, _ := planePaths(t, m, f.sqlOnly); fileExists(agent) {
		t.Error("the SQL-only user scope survived the sweep")
	}
}

func TestGC_SweepStaleSqliteKeepsTenantAndDocumentScopes(t *testing.T) {
	m := newTestManager(t, Config{ScopeTTLMS: 1})
	f := newGCKeepFixture(t, m)
	old := time.Now().Add(-2 * time.Hour)
	for _, k := range []ScopeKey{f.withDocs, f.tenant, f.sqlOnly} {
		backdateSqliteScope(t, m, k, old)
	}
	dropped, err := m.backend.sweepStale(time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("sweepStale: %v", err)
	}
	f.assertSqlite(t, m, dropped)
}

func TestGC_SweepBudgetSqliteKeepsTenantAndDocumentScopes(t *testing.T) {
	m := newTestManager(t, Config{})
	f := newGCKeepFixture(t, m)
	dropped, err := m.backend.sweepBudget(1) // below every scope
	if err != nil {
		t.Fatalf("sweepBudget: %v", err)
	}
	f.assertSqlite(t, m, dropped)
}

func (f gcKeepFixture) assertPostgres(t *testing.T, m *Manager, dropped int) {
	t.Helper()
	if dropped != 1 {
		t.Errorf("dropped = %d, want 1 (only the SQL-only user scope)", dropped)
	}
	scopes, err := m.ListScopes(context.Background())
	if err != nil {
		t.Fatalf("ListScopes: %v", err)
	}
	got := map[ScopeKey]bool{}
	for _, s := range scopes {
		got[s] = true
	}
	if !got[f.withDocs] {
		t.Error("the user scope with documents was dropped")
	}
	if !got[f.tenant] {
		t.Error("the tenant scope was dropped")
	}
	if got[f.sqlOnly] {
		t.Error("the SQL-only user scope survived the sweep")
	}
}

func TestGC_SweepStalePostgresKeepsTenantAndDocumentScopes(t *testing.T) {
	m, raw := pgTestManager(t, Config{ScopeTTLMS: 3600_000})
	f := newGCKeepFixture(t, m)
	for _, k := range []ScopeKey{f.withDocs, f.tenant, f.sqlOnly} {
		if err := m.backend.touchScope(k); err != nil {
			t.Fatalf("touch: %v", err)
		}
	}
	if _, err := raw.Exec(`UPDATE sqlmem_meta.scope_access SET last_used = now() - interval '2 hours'`); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	dropped, err := m.backend.sweepStale(time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("sweepStale: %v", err)
	}
	f.assertPostgres(t, m, dropped)
}

func TestGC_SweepBudgetPostgresKeepsTenantAndDocumentScopes(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	f := newGCKeepFixture(t, m)
	dropped, err := m.backend.sweepBudget(1)
	if err != nil {
		t.Fatalf("sweepBudget: %v", err)
	}
	f.assertPostgres(t, m, dropped)
}
