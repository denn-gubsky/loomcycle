package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// legacyExposuresDDL is workspace_exposures as RFC HI left it (postgres
// 0148): every column but RFC HM's fluid_tree.
const legacyExposuresDDL = `CREATE TABLE workspace_exposures (
	id               TEXT PRIMARY KEY,
	tenant_id        TEXT NOT NULL DEFAULT '',
	user_id          TEXT NOT NULL DEFAULT '',
	workspace_id     TEXT NOT NULL,
	port             INTEGER NOT NULL,
	title            TEXT NOT NULL DEFAULT '',
	kind             TEXT NOT NULL DEFAULT 'page',
	created_at       INTEGER NOT NULL,
	last_used_at     INTEGER NOT NULL,
	workspace_name   TEXT NOT NULL DEFAULT '',
	run_id           TEXT NOT NULL DEFAULT '',
	idle_timeout_s   INTEGER,
	lease_expires_at INTEGER,
	closed_at        INTEGER,
	closed_reason    TEXT NOT NULL DEFAULT ''
)`

// TestWorkspaceExposureFluid_AnUpgradedTableReadsNoTreeAndTakesOne — on a
// database written before RFC HM P1, the column pass adds fluid_tree: an old
// page reads back as no surface, takes a tree by compare-and-set from none,
// and a second open (the ALTER run again) keeps it.
func TestWorkspaceExposureFluid_AnUpgradedTableReadsNoTreeAndTakesOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixNano()
	if _, err := seed.Exec(legacyExposuresDDL); err != nil {
		t.Fatalf("legacy schema: %v", err)
	}
	if _, err := seed.Exec(`INSERT INTO workspace_exposures (id, tenant_id, user_id, workspace_id, port, created_at, last_used_at)
		VALUES ('ex_old', 'acme', 'alice', 'ws1', 8790, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open on a legacy DB must migrate it, got: %v", err)
	}
	old, err := st.WorkspaceExposureGet(ctx, "acme", "ex_old")
	if err != nil || old.FluidTree != nil {
		t.Fatalf("the legacy row after upgrade = %v, %v; want no tree", old.FluidTree, err)
	}
	tree := `{"rev":1,"root":{"id":"a","type":"text"}}`
	if ok, err := st.WorkspaceExposureSetTree(ctx, "acme", "ex_old", nil, &tree); err != nil || !ok {
		t.Fatalf("set tree on the legacy row = %v, %v", ok, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	again, err := Open(path)
	if err != nil {
		t.Fatalf("a second open of the upgraded DB: %v", err)
	}
	defer func() { _ = again.Close() }()
	got, err := again.WorkspaceExposureGet(ctx, "acme", "ex_old")
	if err != nil || got.FluidTree == nil || *got.FluidTree != tree {
		t.Fatalf("after reopening = %v, %v; want the tree", got.FluidTree, err)
	}
}

// TestWorkspaceExposureFluidData_AnUpgradedSurfaceKeepsItsTreeAndTakesData
// — on a database written by RFC HM (fluid_tree, no fluid_data), the column
// pass adds fluid_data: a surface reads back with its tree and no data,
// takes data by compare-and-set from none without its tree moving, and a
// second open (the ALTER run again) keeps both.
func TestWorkspaceExposureFluidData_AnUpgradedSurfaceKeepsItsTreeAndTakesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixNano()
	ddl := legacyExposuresDDL[:len(legacyExposuresDDL)-len("\n)")] + ",\n\tfluid_tree TEXT\n)"
	if _, err := seed.Exec(ddl); err != nil {
		t.Fatalf("RFC HM schema: %v", err)
	}
	tree := `{"rev":1,"root":{"id":"a","type":"text"}}`
	if _, err := seed.Exec(`INSERT INTO workspace_exposures (id, tenant_id, user_id, workspace_id, port, created_at, last_used_at, fluid_tree)
		VALUES ('ex_old', 'acme', 'alice', 'ws1', 8790, ?, ?, ?)`, now, now, tree); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open on an RFC HM DB must migrate it, got: %v", err)
	}
	old, err := st.WorkspaceExposureGet(ctx, "acme", "ex_old")
	if err != nil || old.FluidData != nil || old.FluidTree == nil || *old.FluidTree != tree {
		t.Fatalf("the RFC HM row after upgrade = tree %v, data %v, %v; want its tree and no data", old.FluidTree, old.FluidData, err)
	}
	data := `{"rev":1,"values":{"t":20}}`
	if ok, err := st.WorkspaceExposureSetData(ctx, "acme", "ex_old", nil, &data); err != nil || !ok {
		t.Fatalf("set data on the upgraded row = %v, %v", ok, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	again, err := Open(path)
	if err != nil {
		t.Fatalf("a second open of the upgraded DB: %v", err)
	}
	defer func() { _ = again.Close() }()
	got, err := again.WorkspaceExposureGet(ctx, "acme", "ex_old")
	if err != nil || got.FluidData == nil || *got.FluidData != data || got.FluidTree == nil || *got.FluidTree != tree {
		t.Fatalf("after reopening = tree %v, data %v, %v; want both", got.FluidTree, got.FluidData, err)
	}
}
