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

// TestWorkspaceExposureFluidFeeds_AnUpgradedSurfaceTakesFeedsAndALease — on
// a database written by RFC HR P1 (fluid_tree and fluid_data, no feeds), the
// column pass adds fluid_feeds and the feed lease: a surface reads back with
// its tree and data and no feeds or lease, takes feeds by compare-and-set
// from none and then the feed lease, and a second open (the ALTERs run
// again) keeps all of it and finds it in the feed runner's discovery.
func TestWorkspaceExposureFluidFeeds_AnUpgradedSurfaceTakesFeedsAndALease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixNano()
	ddl := legacyExposuresDDL[:len(legacyExposuresDDL)-len("\n)")] + ",\n\tfluid_tree TEXT,\n\tfluid_data TEXT\n)"
	if _, err := seed.Exec(ddl); err != nil {
		t.Fatalf("RFC HR P1 schema: %v", err)
	}
	tree, data := `{"rev":1,"root":{"id":"a","type":"stat"}}`, `{"rev":1,"values":{"t":20}}`
	if _, err := seed.Exec(`INSERT INTO workspace_exposures (id, tenant_id, user_id, workspace_id, port, created_at, last_used_at, fluid_tree, fluid_data)
		VALUES ('ex_old', 'acme', 'alice', 'ws1', 8790, ?, ?, ?, ?)`, now, now, tree, data); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open on an RFC HR P1 DB must migrate it, got: %v", err)
	}
	old, err := st.WorkspaceExposureGet(ctx, "acme", "ex_old")
	if err != nil || old.FluidFeeds != nil || old.FeedLeaseHolder != "" || old.FeedLeaseExpiresAt != nil ||
		old.FluidTree == nil || *old.FluidTree != tree || old.FluidData == nil || *old.FluidData != data {
		t.Fatalf("the RFC HR P1 row after upgrade = %+v, %v; want its tree and data, no feeds or lease", old, err)
	}
	feeds := `[{"id":"temp","channel":"c","cursor":0}]`
	if ok, err := st.WorkspaceExposureSetFeeds(ctx, "acme", "ex_old", nil, &feeds); err != nil || !ok {
		t.Fatalf("set feeds on the upgraded row = %v, %v", ok, err)
	}
	at := time.Now().UTC()
	if ok, err := st.WorkspaceExposureClaimFeeds(ctx, "acme", "ex_old", "r1", at, at.Add(time.Hour)); err != nil || !ok {
		t.Fatalf("claim the feeds of the upgraded row = %v, %v", ok, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	again, err := Open(path)
	if err != nil {
		t.Fatalf("a second open of the upgraded DB: %v", err)
	}
	defer func() { _ = again.Close() }()
	fed, err := again.WorkspaceExposureListFed(ctx)
	if err != nil || len(fed) != 1 {
		t.Fatalf("after reopening the fed list = %+v, %v; want the one row", fed, err)
	}
	got := fed[0]
	if got.FluidFeeds == nil || *got.FluidFeeds != feeds || got.FeedLeaseHolder != "r1" || got.FeedLeaseExpiresAt == nil ||
		got.FluidTree == nil || *got.FluidTree != tree || got.FluidData == nil || *got.FluidData != data {
		t.Fatalf("after reopening = %+v; want tree, data, feeds and r1's lease", got)
	}
}

// TestWorkspaceExposureFluidDesign_AnUpgradedSurfaceKeepsItsDataAndTakesADesign
// — on a database written by RFC HR P2 (tree, data, feeds and their lease,
// no design), the column pass adds fluid_design: a surface reads back with
// what it had and no design, takes one by compare-and-set from none, and a
// second open (the ALTER run again) keeps it.
func TestWorkspaceExposureFluidDesign_AnUpgradedSurfaceKeepsItsDataAndTakesADesign(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixNano()
	ddl := legacyExposuresDDL[:len(legacyExposuresDDL)-len("\n)")] +
		",\n\tfluid_tree TEXT,\n\tfluid_data TEXT,\n\tfluid_feeds TEXT,\n\tfeed_lease_holder TEXT,\n\tfeed_lease_expires_at INTEGER\n)"
	if _, err := seed.Exec(ddl); err != nil {
		t.Fatalf("RFC HR P2 schema: %v", err)
	}
	tree, data := `{"rev":1,"root":{"id":"a","type":"stat"}}`, `{"rev":1,"values":{"t":20}}`
	if _, err := seed.Exec(`INSERT INTO workspace_exposures (id, tenant_id, user_id, workspace_id, port, created_at, last_used_at, fluid_tree, fluid_data)
		VALUES ('ex_old', 'acme', 'alice', 'ws1', 8790, ?, ?, ?, ?)`, now, now, tree, data); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open on an RFC HR P2 DB must migrate it, got: %v", err)
	}
	old, err := st.WorkspaceExposureGet(ctx, "acme", "ex_old")
	if err != nil || old.FluidDesign != nil || old.FluidTree == nil || *old.FluidTree != tree || old.FluidData == nil || *old.FluidData != data {
		t.Fatalf("the RFC HR P2 row after upgrade = %+v, %v; want its tree and data, no design", old, err)
	}
	design := `{"rev":1,"system":"paper","theme":"auto"}`
	if ok, err := st.WorkspaceExposureSetDesign(ctx, "acme", "ex_old", nil, &design); err != nil || !ok {
		t.Fatalf("set the design of the upgraded row = %v, %v", ok, err)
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
	if err != nil || got.FluidDesign == nil || *got.FluidDesign != design || got.FluidData == nil || *got.FluidData != data {
		t.Fatalf("after reopening = %+v, %v; want the design and the data", got, err)
	}
}
