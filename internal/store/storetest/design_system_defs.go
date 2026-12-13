package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HM Amendment 4 §A4.9 — a tenant's stored design systems
// (store.DesignSystemDefStore).

// RunDesignSystemDefs asserts the design_system_defs contract against a
// backend, each case on a fresh store from factory. Its own runner beside
// Run, as RunEgressRouteDefs is, so Run stays in its length budget.
func RunDesignSystemDefs(t *testing.T, factory Factory) {
	t.Helper()
	for name, fn := range map[string]func(*testing.T, store.Store){
		"CreateNumbersVersionsPerTenantAndName": testDesignSystemDefCreateNumbersVersions,
		"ActivePointerFollowsPromoteAndRetire":  testDesignSystemDefActivePointer,
		"TenantsDoNotSeeEachOther":              testDesignSystemDefTenantsDoNotSeeEachOther,
		"DefinitionKeepsItsKeyOrder":            testDesignSystemDefDefinitionKeepsKeyOrder,
		"SnapshotRestoreIsIdempotent":           testDesignSystemDefSnapshotRestore,
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			fn(t, s)
		})
	}
}

func mkDesignDef(tenant, name, id string) store.DesignSystemDefRow {
	return store.DesignSystemDefRow{DefID: id, TenantID: tenant, Name: name,
		Definition: json.RawMessage(`{"label":"` + name + `"}`), ContentSHA256: "sha-" + id, CreatedByAgentID: "designer"}
}

func mustCreateDesign(t *testing.T, s store.Store, row store.DesignSystemDefRow) store.DesignSystemDefRow {
	t.Helper()
	got, err := s.DesignSystemDefCreate(context.Background(), row)
	if err != nil {
		t.Fatalf("create %s: %v", row.DefID, err)
	}
	return got
}

func testDesignSystemDefCreateNumbersVersions(t *testing.T, s store.Store) {
	ctx := context.Background()
	v1 := mustCreateDesign(t, s, mkDesignDef("t1", "acme", "dsd_1"))
	v2row := mkDesignDef("t1", "acme", "dsd_2")
	v2row.ParentDefID = v1.DefID
	v2 := mustCreateDesign(t, s, v2row)
	other := mustCreateDesign(t, s, mkDesignDef("t1", "brand", "dsd_3"))
	if v1.Version != 1 || v2.Version != 2 || other.Version != 1 {
		t.Fatalf("versions %d %d %d, want 1 2 1", v1.Version, v2.Version, other.Version)
	}
	got, err := s.DesignSystemDefGet(ctx, "t1", "dsd_2")
	if err != nil {
		t.Fatal(err)
	}
	if got.ParentDefID != "dsd_1" || got.ContentSHA256 != "sha-dsd_2" || got.CreatedByAgentID != "designer" ||
		got.CreatedAt.IsZero() || string(got.Definition) != `{"label":"acme"}` || got.Retired {
		t.Errorf("read back %+v", got)
	}
	list, err := s.DesignSystemDefListByName(ctx, "t1", "acme")
	if err != nil || len(list) != 2 || list[0].Version != 2 {
		t.Fatalf("list by name: %+v, %v", list, err)
	}
	if _, err := s.DesignSystemDefCreate(ctx, mkDesignDef("t1", "acme", "dsd_1")); err == nil {
		t.Error("a def_id already used was stored again")
	}
}

func testDesignSystemDefActivePointer(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustCreateDesign(t, s, mkDesignDef("t1", "acme", "dsd_1"))
	mustCreateDesign(t, s, mkDesignDef("t1", "acme", "dsd_2"))
	var nf *store.ErrNotFound
	if _, err := s.DesignSystemDefGetActive(ctx, "t1", "acme"); !errors.As(err, &nf) {
		t.Fatalf("no pointer yet: %v, want not found", err)
	}
	if err := s.DesignSystemDefSetActive(ctx, "t1", "acme", "dsd_1", "a1"); err != nil {
		t.Fatal(err)
	}
	if names, _ := s.DesignSystemDefListNames(ctx, "t1"); len(names) != 1 || names[0].ActiveVersion != 1 || names[0].LatestVersion != 2 {
		t.Fatalf("an older active version: %+v", names)
	}
	if err := s.DesignSystemDefSetActive(ctx, "t1", "acme", "dsd_2", "a1"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.DesignSystemDefGetActive(ctx, "t1", "acme"); err != nil || got.DefID != "dsd_2" {
		t.Fatalf("active %+v, %v", got, err)
	}
	if err := s.DesignSystemDefSetActive(ctx, "t1", "brand", "dsd_2", "a1"); err == nil {
		t.Error("a version was promoted under another name")
	}
	names, err := s.DesignSystemDefListNames(ctx, "t1")
	if err != nil || len(names) != 1 || names[0].ActiveDefID != "dsd_2" || names[0].VersionCount != 2 || names[0].LiveVersionCount != 2 || names[0].LatestVersion != 2 {
		t.Fatalf("names %+v, %v", names, err)
	}
	// Retiring a version that is not active keeps the pointer.
	if err := s.DesignSystemDefSetRetired(ctx, "t1", "dsd_1", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.DesignSystemDefGetActive(ctx, "t1", "acme"); got.DefID != "dsd_2" {
		t.Fatalf("retiring another version moved the pointer to %q", got.DefID)
	}
	if err := s.DesignSystemDefSetActive(ctx, "t1", "acme", "dsd_1", "a1"); err == nil {
		t.Error("a retired version was promoted")
	}
	// Retiring the active version clears the pointer.
	if err := s.DesignSystemDefSetRetired(ctx, "t1", "dsd_2", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DesignSystemDefGetActive(ctx, "t1", "acme"); !errors.As(err, &nf) {
		t.Fatalf("after retiring the active version: %v, want not found", err)
	}
	if active, err := s.DesignSystemDefListActive(ctx, "t1"); err != nil || len(active) != 0 {
		t.Fatalf("active list %+v, %v", active, err)
	}
	names, _ = s.DesignSystemDefListNames(ctx, "t1")
	if len(names) != 1 || names[0].LiveVersionCount != 0 || names[0].ActiveDefID != "" {
		t.Fatalf("names after retire %+v", names)
	}
	if err := s.DesignSystemDefSetRetired(ctx, "t1", "dsd_2", false); err != nil {
		t.Fatal(err)
	}
	if err := s.DesignSystemDefSetActive(ctx, "t1", "acme", "dsd_2", "a1"); err != nil {
		t.Fatalf("an un-retired version: %v", err)
	}
}

// A design is used only inside its own tenant: no read returns another
// tenant's row, by def_id or by name, and no write reaches it.
func testDesignSystemDefTenantsDoNotSeeEachOther(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustCreateDesign(t, s, mkDesignDef("tA", "acme", "dsd_a"))
	if err := s.DesignSystemDefSetActive(ctx, "tA", "acme", "dsd_a", ""); err != nil {
		t.Fatal(err)
	}
	var nf *store.ErrNotFound
	if _, err := s.DesignSystemDefGet(ctx, "tB", "dsd_a"); !errors.As(err, &nf) {
		t.Errorf("get by def_id across tenants: %v", err)
	}
	if _, err := s.DesignSystemDefGetActive(ctx, "tB", "acme"); !errors.As(err, &nf) {
		t.Errorf("get active across tenants: %v", err)
	}
	if rows, _ := s.DesignSystemDefListByName(ctx, "tB", "acme"); len(rows) != 0 {
		t.Errorf("list by name across tenants: %d rows", len(rows))
	}
	if rows, _ := s.DesignSystemDefListActive(ctx, "tB"); len(rows) != 0 {
		t.Errorf("list active across tenants: %d rows", len(rows))
	}
	if names, _ := s.DesignSystemDefListNames(ctx, "tB"); len(names) != 0 {
		t.Errorf("list names across tenants: %d", len(names))
	}
	if err := s.DesignSystemDefSetActive(ctx, "tB", "acme", "dsd_a", ""); err == nil {
		t.Error("tenant B promoted tenant A's version")
	}
	if err := s.DesignSystemDefSetRetired(ctx, "tB", "dsd_a", true); !errors.As(err, &nf) {
		t.Errorf("tenant B retired tenant A's version: %v", err)
	}
	// The same name in tenant B is its own lineage, from version 1.
	if got := mustCreateDesign(t, s, mkDesignDef("tB", "acme", "dsd_b")); got.Version != 1 {
		t.Errorf("tenant B's first version is %d", got.Version)
	}
	if got, err := s.DesignSystemDefGetActive(ctx, "tA", "acme"); err != nil || got.DefID != "dsd_a" || got.Retired {
		t.Errorf("tenant A's design after B's writes: %+v, %v", got, err)
	}
}

// The body comes back byte for byte: a JSON column that reorders keys would
// reorder a design's themes, and auto draws the first of a scheme.
func testDesignSystemDefDefinitionKeepsKeyOrder(t *testing.T, s store.Store) {
	row := mkDesignDef("t1", "acme", "dsd_1")
	row.Definition = json.RawMessage(`{"themes":{"zeta":{"scheme":"light"},"alpha":{"scheme":"light"}},"label":"x"}`)
	mustCreateDesign(t, s, row)
	got, err := s.DesignSystemDefGet(context.Background(), "t1", "dsd_1")
	if err != nil || string(got.Definition) != string(row.Definition) {
		t.Fatalf("definition %s, %v", got.Definition, err)
	}
}

func testDesignSystemDefSnapshotRestore(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustCreateDesign(t, s, mkDesignDef("t1", "acme", "dsd_1"))
	if err := s.DesignSystemDefSetActive(ctx, "t1", "acme", "dsd_1", "a1"); err != nil {
		t.Fatal(err)
	}
	rows, err := s.SnapshotReadDesignSystemDefs(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("snapshot read %+v, %v", rows, err)
	}
	active, err := s.SnapshotReadDesignSystemDefActive(ctx)
	if err != nil || len(active) != 1 || active[0].DefID != "dsd_1" || active[0].PromotedByAgentID != "a1" {
		t.Fatalf("snapshot read active %+v, %v", active, err)
	}
	// Into a store that holds them: nothing is inserted.
	if ok, err := s.SnapshotRestoreDesignSystemDef(ctx, rows[0]); err != nil || ok {
		t.Errorf("restore over the same row: %v, %v", ok, err)
	}
	if ok, err := s.SnapshotRestoreDesignSystemDefActive(ctx, active[0]); err != nil || ok {
		t.Errorf("restore over the same pointer: %v, %v", ok, err)
	}
	// A new row restores; its pointer restores only when its version is
	// there, in the same tenant.
	fresh := rows[0]
	fresh.DefID, fresh.TenantID = "dsd_9", "t2"
	if ok, err := s.SnapshotRestoreDesignSystemDef(ctx, fresh); err != nil || !ok {
		t.Fatalf("restore a new row: %v, %v", ok, err)
	}
	if ok, err := s.SnapshotRestoreDesignSystemDefActive(ctx, store.DesignSystemDefActiveEntry{TenantID: "t3", Name: "acme", DefID: "dsd_9"}); err != nil || ok {
		t.Errorf("a pointer to another tenant's version restored: %v, %v", ok, err)
	}
	if ok, err := s.SnapshotRestoreDesignSystemDefActive(ctx, store.DesignSystemDefActiveEntry{TenantID: "t2", Name: "acme", DefID: "dsd_9"}); err != nil || !ok {
		t.Errorf("a pointer to its own version: %v, %v", ok, err)
	}
	got, err := s.DesignSystemDefGetActive(ctx, "t2", "acme")
	if err != nil || got.Version != rows[0].Version || string(got.Definition) != string(rows[0].Definition) {
		t.Errorf("restored active %+v, %v", got, err)
	}
}
