package sqlmem

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

// stampRun asks a fresh process (a Manager of its own) for the scope at stamp and
// reports whether it had to provision.
func stampRun(t *testing.T, cfg Config, key ScopeKey, stamp string) bool {
	t.Helper()
	m, err := NewPostgres(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	return stampOn(t, m, key, stamp)
}

func stampOn(t *testing.T, m *Manager, key ScopeKey, stamp string) (ran bool) {
	t.Helper()
	ctx := context.Background()
	doc := m.DocPlane()
	if err := doc.EnsureStamped(ctx, key, stamp, func() error {
		ran = true
		if _, err := doc.Exec(ctx, key, `CREATE TABLE IF NOT EXISTS documents (id text)`, nil, 0); err != nil {
			return err
		}
		return doc.AdoptAgentTables(ctx, key, nil)
	}); err != nil {
		t.Fatal(err)
	}
	return ran
}

func TestPostgres_EnsureStampedSkipsAScopeAtTheSameVersion(t *testing.T) {
	m, raw := pgTestManager(t, Config{})
	cfg, key := m.cfg, agentKey("t1", "stamped")
	ctx := context.Background()

	if !stampRun(t, cfg, key, "v1") {
		t.Fatal("a new scope was not provisioned")
	}
	if stampRun(t, cfg, key, "v1") {
		t.Error("a stamped scope was provisioned again")
	}
	if stampRun(t, cfg, agentKey("t1", "other"), "v1") != true {
		t.Error("another scope was taken for the stamped one")
	}
	if !stampRun(t, cfg, key, "v2") {
		t.Error("a new version did not provision")
	}
	if stampRun(t, cfg, key, "v2") {
		t.Error("the new version was not recorded")
	}

	// A replica from before the stamp drops and recreates the schema without
	// touching the stamp's row.
	schema := docSchemaOf(t, m, key)
	for _, s := range []string{`DROP SCHEMA ` + q(schema) + ` CASCADE`, `CREATE SCHEMA ` + q(schema)} {
		if _, err := raw.ExecContext(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if !stampRun(t, cfg, key, "v2") {
		t.Error("the stamp of a dropped schema vouched for its successor")
	}
}

func TestPostgres_DropAndRestoreClearTheStamp(t *testing.T) {
	m, raw := pgTestManager(t, Config{})
	cfg, key := m.cfg, agentKey("t1", "stamped")
	ctx := context.Background()
	stampRun(t, cfg, key, "v1")
	schema := docSchemaOf(t, m, key)

	dump, err := m.ExportScope(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RestoreScope(ctx, key, dump); err != nil {
		t.Fatal(err)
	}
	if n := stampRows(t, raw, schema); n != 0 {
		t.Errorf("a restored scope kept %d stamp rows, want 0", n)
	}

	// An archive from before the split has no document part: its document tables
	// land on the agent plane and still have to be moved.
	stampRun(t, cfg, key, "v1")
	if err := m.backend.restorePlanes(ctx, key, &ScopeDump{}, nil); err != nil {
		t.Fatal(err)
	}
	if n := stampRows(t, raw, schema); n != 0 {
		t.Errorf("a scope restored from an old archive kept %d stamp rows, want 0", n)
	}

	stampRun(t, cfg, key, "v1")
	if n := stampRows(t, raw, schema); n != 1 {
		t.Fatalf("%d stamp rows after provisioning, want 1", n)
	}
	if _, err := m.DropScope(ctx, key); err != nil {
		t.Fatal(err)
	}
	if n := stampRows(t, raw, schema); n != 0 {
		t.Errorf("a dropped scope kept %d stamp rows, want 0", n)
	}
}

// A failed provisioning is not recorded: the next process tries again.
func TestPostgres_AFailedProvisioningIsNotStamped(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	key := agentKey("t1", "failed")
	boom := errors.New("boom")
	if err := m.DocPlane().EnsureStamped(context.Background(), key, "v1", func() error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the provisioning error", err)
	}
	if !stampRun(t, m.cfg, key, "v1") {
		t.Error("a failed provisioning was stamped")
	}
}

func TestSqlmem_EnsureStampedRunsOncePerProcessOnSqlite(t *testing.T) {
	m, err := New(Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	key, runs := agentKey("t1", "a"), 0
	for range 3 {
		if err := m.EnsureStamped(context.Background(), key, "v1", func() error { runs++; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if runs != 1 {
		t.Errorf("provisioned %d times, want 1", runs)
	}
	m.ForgetEnsured(key)
	_ = m.EnsureStamped(context.Background(), key, "v1", func() error { runs++; return nil })
	if runs != 2 {
		t.Errorf("provisioned %d times after ForgetEnsured, want 2", runs)
	}
}

func docSchemaOf(t *testing.T, m *Manager, key ScopeKey) string {
	t.Helper()
	schema, _, err := m.pgNames(key.wholeScope())
	if err != nil {
		t.Fatal(err)
	}
	doc, _, ok := pgDocPair(schema)
	if !ok {
		t.Fatalf("no doc schema for %s", schema)
	}
	return doc
}

func stampRows(t *testing.T, raw *sql.DB, schema string) (n int) {
	t.Helper()
	if err := raw.QueryRow(`SELECT count(*) FROM sqlmem_meta.scope_schema WHERE schema_name = $1`, schema).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
