package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

func mkExposure(id, tenant, workspaceID string, port int) store.WorkspaceExposure {
	return store.WorkspaceExposure{ID: id, TenantID: tenant, UserID: "alice", WorkspaceID: workspaceID, Port: port,
		Title: "t", Kind: store.WorkspaceExposurePage}
}

// An exposure reads back whole; its workspace holds at most max and one per
// port; another tenant reads none of it; touch and the idle list agree.
func testWorkspaceExposuresAreBoundedAndTenantScoped(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	e, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex1", "acme", "ws1", 8000), 2)
	if err != nil {
		t.Fatal(err)
	}
	if e.Port != 8000 || e.UserID != "alice" || e.Kind != store.WorkspaceExposurePage || e.CreatedAt.IsZero() || e.LastUsedAt.IsZero() {
		t.Errorf("read back %+v", e)
	}
	var conflict *store.ErrConflict
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex2", "acme", "ws1", 8000), 2); !errors.As(err, &conflict) {
		t.Errorf("a second exposure of one port = %v, want a conflict", err)
	}
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex3", "acme", "ws1", 8001), 2); err != nil {
		t.Fatal(err)
	}
	var lim *store.ErrExposureLimit
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex4", "acme", "ws1", 8002), 2); !errors.As(err, &lim) {
		t.Errorf("a third exposure past max 2 = %v, want the limit", err)
	}
	var nf *store.ErrNotFound
	if _, err := s.WorkspaceExposureGet(ctx, "other", "ex1"); !errors.As(err, &nf) {
		t.Errorf("another tenant's get = %v, want not found", err)
	}
	if l, _ := s.WorkspaceExposureListByWorkspace(ctx, "other", "ws1"); len(l) != 0 {
		t.Errorf("another tenant's list = %v", l)
	}
	if ok, _ := s.WorkspaceExposureClose(ctx, "other", "ex1", store.WorkspaceExposureClosedUnexposed, time.Now()); ok {
		t.Error("another tenant closed the exposure")
	}
	if l, _ := s.WorkspaceExposureListByWorkspace(ctx, "acme", "ws1"); len(l) != 2 {
		t.Errorf("list = %v", l)
	}
	later := time.Now().Add(time.Hour)
	if err := s.WorkspaceExposureTouch(ctx, "acme", "ex1", later); err != nil {
		t.Fatal(err)
	}
	idle, err := s.WorkspaceExposureListIdle(ctx, time.Now().Add(time.Minute))
	if err != nil || len(idle) != 1 || idle[0].ID != "ex3" {
		t.Errorf("idle = %v, %v; want ex3 only (ex1 was touched)", idle, err)
	}
	if ok, err := s.WorkspaceExposureClose(ctx, "acme", "ex3", store.WorkspaceExposureClosedIdle, time.Now()); !ok || err != nil {
		t.Errorf("close = %v, %v", ok, err)
	}
}

// Deleting a workspace closes its live exposures (released) and keeps the
// rows, and touches no other workspace's.
func testWorkspaceExposuresGoWithTheirWorkspace(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	createWorkspace(t, s, mkWorkspace("ws2", "acme", "run1", "v", "wk1"))
	for _, e := range []store.WorkspaceExposure{mkExposure("ex1", "acme", "ws1", 8000), mkExposure("ex2", "acme", "ws2", 8000)} {
		if _, err := s.WorkspaceExposureCreate(ctx, e, 2); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.WorkspaceDelete(ctx, "acme", "ws1"); !ok || err != nil {
		t.Fatalf("delete workspace = %v, %v", ok, err)
	}
	got, err := s.WorkspaceExposureGet(ctx, "acme", "ex1")
	if err != nil || got.Live() || got.ClosedReason != store.WorkspaceExposureClosedReleased {
		t.Errorf("the deleted workspace's exposure = %+v, %v; want kept, closed released", got, err)
	}
	if l, _ := s.WorkspaceExposureListByUser(ctx, "acme", "alice"); len(l) != 1 || l[0].ID != "ex2" {
		t.Errorf("the user's live pages = %v, want ex2 only", l)
	}
	if e, err := s.WorkspaceExposureGet(ctx, "acme", "ex2"); err != nil || !e.Live() {
		t.Errorf("another workspace's exposure: %+v, %v", e, err)
	}
}

// RFC HI P1: a row carries its new fields both ways (nil and a value); a
// closed row is kept, read back by Get only, holds neither the count nor its
// port, is closed once, and is purged only after the given time.
func testWorkspaceExposuresKeepClosedRows(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	plain, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex1", "acme", "ws1", 8000), 2)
	if err != nil {
		t.Fatal(err)
	}
	if plain.IdleTimeoutS != nil || plain.LeaseExpiresAt != nil || plain.ClosedAt != nil || plain.ClosedReason != "" ||
		plain.WorkspaceName != "" || plain.RunID != "" || !plain.Live() {
		t.Errorf("a row without the new fields read back %+v; want nil and empty", plain)
	}
	idle := 3600
	withAll := mkExposure("ex2", "acme", "ws1", 8001)
	withAll.WorkspaceName, withAll.RunID, withAll.IdleTimeoutS = "w", "run1", &idle
	got, err := s.WorkspaceExposureCreate(ctx, withAll, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got.IdleTimeoutS == nil || *got.IdleTimeoutS != 3600 || got.WorkspaceName != "w" || got.RunID != "run1" {
		t.Errorf("a row with the new fields read back %+v", got)
	}
	closedAt := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Microsecond)
	if ok, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedUnexposed, closedAt); !ok || err != nil {
		t.Fatalf("close = %v, %v", ok, err)
	}
	if ok, _ := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedIdle, time.Now()); ok {
		t.Error("a closed row closed again")
	}
	c, err := s.WorkspaceExposureGet(ctx, "acme", "ex1")
	if err != nil || c.Live() || !c.ClosedAt.Equal(closedAt) || c.ClosedReason != store.WorkspaceExposureClosedUnexposed {
		t.Errorf("the closed row = %+v, %v; want closed unexposed at %v", c, err, closedAt)
	}
	if l, _ := s.WorkspaceExposureListByWorkspace(ctx, "acme", "ws1"); len(l) != 1 || l[0].ID != "ex2" {
		t.Errorf("the workspace's list = %v, want the live ex2 only", l)
	}
	if l, _ := s.WorkspaceExposureListByUser(ctx, "acme", "alice"); len(l) != 1 || l[0].ID != "ex2" {
		t.Errorf("the user's list = %v, want the live ex2 only", l)
	}
	if l, _ := s.WorkspaceExposureListByUser(ctx, "other", "alice"); len(l) != 0 {
		t.Errorf("another tenant's user list = %v", l)
	}
	if l, _ := s.WorkspaceExposureListIdle(ctx, time.Now().Add(time.Hour)); len(l) != 1 || l[0].ID != "ex2" {
		t.Errorf("the idle list = %v, want the live ex2 only", l)
	}
	if err := s.WorkspaceExposureTouch(ctx, "acme", "ex1", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if c2, _ := s.WorkspaceExposureGet(ctx, "acme", "ex1"); !c2.LastUsedAt.Equal(c.LastUsedAt) {
		t.Error("a touch moved a closed row")
	}
	// The closed row holds neither the count (max 2) nor port 8000.
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex3", "acme", "ws1", 8000), 2); err != nil {
		t.Fatalf("a new page on a closed page's port, within the live count: %v", err)
	}
	if n, err := s.WorkspaceExposurePurgeClosed(ctx, closedAt); n != 0 || err != nil {
		t.Errorf("purge before the close = %d, %v; want none", n, err)
	}
	if n, err := s.WorkspaceExposurePurgeClosed(ctx, time.Now()); n != 1 || err != nil {
		t.Errorf("purge after the close = %d, %v; want the one closed row", n, err)
	}
	var nf *store.ErrNotFound
	if _, err := s.WorkspaceExposureGet(ctx, "acme", "ex1"); !errors.As(err, &nf) {
		t.Errorf("the purged row = %v, want not found", err)
	}
	for _, id := range []string{"ex2", "ex3"} {
		if _, err := s.WorkspaceExposureGet(ctx, "acme", id); err != nil {
			t.Errorf("the purge took live %s: %v", id, err)
		}
	}
}

// RFC HI §2: the lease is the latest end any client asked for, written on a
// live row only, cleared for every client at once, and read back by Get and
// the lists; another tenant and a closed row are not found.
func testWorkspaceExposureLeaseLatestExpiryWins(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	for _, id := range []string{"ex1", "ex2"} {
		if _, err := s.WorkspaceExposureCreate(ctx, mkExposure(id, "acme", "ws1", map[string]int{"ex1": 8000, "ex2": 8001}[id]), 2); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now().UTC().Truncate(time.Millisecond)
	far, near := base.Add(2*time.Hour), base.Add(time.Hour)
	if end, err := s.WorkspaceExposureExtendLease(ctx, "acme", "ex1", far); err != nil || !end.Equal(far) {
		t.Fatalf("first lease = %v, %v; want %v", end, err, far)
	}
	if end, err := s.WorkspaceExposureExtendLease(ctx, "acme", "ex1", near); err != nil || !end.Equal(far) {
		t.Errorf("a shorter lease = %v, %v; want the later end %v kept", end, err, far)
	}
	further := far.Add(time.Hour)
	if end, err := s.WorkspaceExposureExtendLease(ctx, "acme", "ex1", further); err != nil || !end.Equal(further) {
		t.Errorf("a longer lease = %v, %v; want %v", end, err, further)
	}
	if e, _ := s.WorkspaceExposureGet(ctx, "acme", "ex1"); e.LeaseExpiresAt == nil || !e.LeaseExpiresAt.Equal(further) {
		t.Errorf("get reads lease %v, want %v", e.LeaseExpiresAt, further)
	}
	if l, _ := s.WorkspaceExposureListByWorkspace(ctx, "acme", "ws1"); len(l) != 2 || l[0].LeaseExpiresAt == nil || l[1].LeaseExpiresAt != nil {
		t.Errorf("list = %+v, want ex1 leased and ex2 not", l)
	}
	var nf *store.ErrNotFound
	if _, err := s.WorkspaceExposureExtendLease(ctx, "other", "ex1", further); !errors.As(err, &nf) {
		t.Errorf("another tenant's lease = %v, want not found", err)
	}
	if _, err := s.WorkspaceExposureExtendLease(ctx, "acme", "nope", further); !errors.As(err, &nf) {
		t.Errorf("an unknown exposure's lease = %v, want not found", err)
	}
	if ok, _ := s.WorkspaceExposureClearLease(ctx, "other", "ex1"); ok {
		t.Error("another tenant cleared the lease")
	}
	if ok, err := s.WorkspaceExposureClearLease(ctx, "acme", "ex1"); !ok || err != nil {
		t.Fatalf("clear = %v, %v", ok, err)
	}
	if e, _ := s.WorkspaceExposureGet(ctx, "acme", "ex1"); e.LeaseExpiresAt != nil {
		t.Errorf("after clear the lease reads %v, want none", e.LeaseExpiresAt)
	}
	// After a clear a shorter end is taken again: nothing is left to win.
	if end, err := s.WorkspaceExposureExtendLease(ctx, "acme", "ex1", near); err != nil || !end.Equal(near) {
		t.Errorf("a lease after the clear = %v, %v; want %v", end, err, near)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedIdle, base); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkspaceExposureExtendLease(ctx, "acme", "ex1", further); !errors.As(err, &nf) {
		t.Errorf("a closed exposure's lease = %v, want not found", err)
	}
	if ok, _ := s.WorkspaceExposureClearLease(ctx, "acme", "ex1"); ok {
		t.Error("a closed exposure's lease was cleared")
	}
	if e, _ := s.WorkspaceExposureGet(ctx, "acme", "ex1"); e.LeaseExpiresAt == nil || !e.LeaseExpiresAt.Equal(near) {
		t.Errorf("the closed row's lease = %v, want it as it closed (%v)", e.LeaseExpiresAt, near)
	}
}

// A surface's tree (RFC HM D7) moves one command at a time: a write lands
// only while the tree is still the one it was written against, another
// tenant writes nothing, every read carries the tree, and a closed page's
// tree is never written.
func testWorkspaceExposureTreeIsACompareAndSet(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex1", "acme", "ws1", 8790), 4); err != nil {
		t.Fatal(err)
	}
	str := func(v string) *string { return &v }
	tree := func() *string {
		t.Helper()
		e, err := s.WorkspaceExposureGet(ctx, "acme", "ex1")
		if err != nil {
			t.Fatal(err)
		}
		return e.FluidTree
	}
	if got := tree(); got != nil {
		t.Fatalf("a new exposure has tree %q, want none", *got)
	}
	r1, r2 := str(`{"rev":1,"root":{"id":"a","type":"text"}}`), str(`{"rev":2,"root":{"id":"b","type":"text"}}`)
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", r1, r2); err != nil || ok {
		t.Fatalf("a write against a tree that is not there = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", nil, r1); err != nil || !ok {
		t.Fatalf("the first tree = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", nil, r2); err != nil || ok {
		t.Fatalf("a second first tree = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetTree(ctx, "other", "ex1", r1, r2); err != nil || ok {
		t.Fatalf("another tenant's write = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", r1, r2); err != nil || !ok {
		t.Fatalf("the next revision = %v, %v", ok, err)
	}
	if got := tree(); got == nil || *got != *r2 {
		t.Fatalf("tree = %v, want revision 2", got)
	}
	list, err := s.WorkspaceExposureListByWorkspace(ctx, "acme", "ws1")
	if err != nil || len(list) != 1 || list[0].FluidTree == nil || *list[0].FluidTree != *r2 {
		t.Fatalf("the list does not carry the tree: %+v, %v", list, err)
	}
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", r2, nil); err != nil || !ok {
		t.Fatalf("clearing = %v, %v", ok, err)
	}
	if got := tree(); got != nil {
		t.Fatalf("a cleared tree reads %q", *got)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedUnexposed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", nil, r1); err != nil || ok {
		t.Fatalf("a closed page's tree was written: %v, %v", ok, err)
	}
}

// exposureFluid reads the tenant's exposure and returns its tree and data.
func exposureFluid(t *testing.T, s store.Store, tenantID, id string) (tree, data *string) {
	t.Helper()
	e, err := s.WorkspaceExposureGet(context.Background(), tenantID, id)
	if err != nil {
		t.Fatal(err)
	}
	return e.FluidTree, e.FluidData
}

// A surface's data model (RFC HR §1) moves as its tree does: a write lands
// only while the data is still the text it was written against, another
// tenant writes nothing, every read carries the data, and a closed page's
// data is never written.
func testWorkspaceExposureDataIsACompareAndSet(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex1", "acme", "ws1", 8790), 4); err != nil {
		t.Fatal(err)
	}
	str := func(v string) *string { return &v }
	if _, got := exposureFluid(t, s, "acme", "ex1"); got != nil {
		t.Fatalf("a new exposure has data %q, want none", *got)
	}
	d1, d2 := str(`{"rev":1,"values":{"t":20}}`), str(`{"rev":2,"values":{"t":21}}`)
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", d1, d2); err != nil || ok {
		t.Fatalf("a write against data that is not there = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", nil, d1); err != nil || !ok {
		t.Fatalf("the first data = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", nil, d2); err != nil || ok {
		t.Fatalf("a second first data = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "other", "ex1", d1, d2); err != nil || ok {
		t.Fatalf("another tenant's write = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", d1, d2); err != nil || !ok {
		t.Fatalf("the next revision = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", d1, d1); err != nil || ok {
		t.Fatalf("a write against a stale revision = %v, %v; want false", ok, err)
	}
	if _, got := exposureFluid(t, s, "acme", "ex1"); got == nil || *got != *d2 {
		t.Fatalf("data = %v, want revision 2", got)
	}
	list, err := s.WorkspaceExposureListByWorkspace(ctx, "acme", "ws1")
	if err != nil || len(list) != 1 || list[0].FluidData == nil || *list[0].FluidData != *d2 {
		t.Fatalf("the list does not carry the data: %+v, %v", list, err)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", d2, nil); err != nil || !ok {
		t.Fatalf("clearing = %v, %v", ok, err)
	}
	if _, got := exposureFluid(t, s, "acme", "ex1"); got != nil {
		t.Fatalf("cleared data reads %q", *got)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedUnexposed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", nil, d1); err != nil || ok {
		t.Fatalf("a closed page's data was written: %v, %v", ok, err)
	}
}

// The tree and the data model are two compare-and-sets on two columns (RFC
// HR D5): a data write never moves the tree, and a tree write never moves
// the data, so neither writer's base goes stale by the other's write.
func testWorkspaceExposureDataAndTreeAreIndependent(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex1", "acme", "ws1", 8790), 4); err != nil {
		t.Fatal(err)
	}
	str := func(v string) *string { return &v }
	tree1, tree2 := str(`{"rev":1,"root":{"id":"a","type":"stat"}}`), str(`{"rev":2,"root":{"id":"a","type":"gauge"}}`)
	data1, data2 := str(`{"rev":1,"values":{"t":20}}`), str(`{"rev":2,"values":{"t":21}}`)
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", nil, tree1); err != nil || !ok {
		t.Fatalf("the first tree = %v, %v", ok, err)
	}
	if tr, d := exposureFluid(t, s, "acme", "ex1"); d != nil || tr == nil || *tr != *tree1 {
		t.Fatalf("after a tree write: tree %v, data %v; want tree 1 and no data", tr, d)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", nil, data1); err != nil || !ok {
		t.Fatalf("the first data beside a tree = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", data1, data2); err != nil || !ok {
		t.Fatalf("the second data = %v, %v", ok, err)
	}
	if tr, _ := exposureFluid(t, s, "acme", "ex1"); tr == nil || *tr != *tree1 {
		t.Fatalf("data writes moved the tree to %v", tr)
	}
	// The tree's writer still holds tree 1 as its base: the data writes
	// must not have made it stale.
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", tree1, tree2); err != nil || !ok {
		t.Fatalf("a tree write after data writes = %v, %v", ok, err)
	}
	if _, d := exposureFluid(t, s, "acme", "ex1"); d == nil || *d != *data2 {
		t.Fatalf("a tree write moved the data to %v", d)
	}
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", tree2, nil); err != nil || !ok {
		t.Fatalf("clearing the tree = %v, %v", ok, err)
	}
	if tr, d := exposureFluid(t, s, "acme", "ex1"); tr != nil || d == nil || *d != *data2 {
		t.Fatalf("after clearing the tree: tree %v, data %v; want no tree and data 2", tr, d)
	}
}

// Closing a page drops its data model in the same write (RFC HR, Privacy:
// it may hold a person's private values, and no reader serves a closed
// page) and keeps its tree, as a closed row always has.
func testWorkspaceExposureCloseDropsDataKeepsTree(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex1", "acme", "ws1", 8790), 4); err != nil {
		t.Fatal(err)
	}
	str := func(v string) *string { return &v }
	tree, data := str(`{"rev":1,"root":{"id":"a","type":"stat"}}`), str(`{"rev":1,"values":{"pos":[50.45,30.52]}}`)
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", nil, tree); err != nil || !ok {
		t.Fatalf("set tree = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", nil, data); err != nil || !ok {
		t.Fatalf("set data = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedReleased, time.Now()); err != nil || !ok {
		t.Fatalf("close = %v, %v", ok, err)
	}
	tr, d := exposureFluid(t, s, "acme", "ex1")
	if d != nil {
		t.Fatalf("a closed page still holds its data %q", *d)
	}
	if tr == nil || *tr != *tree {
		t.Fatalf("a closed page's tree = %v, want it kept", tr)
	}
}

// A surface's design (RFC HM Amendment 4, §A4.10) is a compare-and-set of
// its own: a write lands only while the design is still the text it was
// written against, another tenant writes nothing, every read carries the
// design, a design write moves neither the tree nor the data, and a closed
// page's design is never written.
func testWorkspaceExposureDesignIsACompareAndSet(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws1", "acme", "run1", "w", "wk1"))
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex1", "acme", "ws1", 8790), 4); err != nil {
		t.Fatal(err)
	}
	str := func(v string) *string { return &v }
	design := func() *string {
		e, err := s.WorkspaceExposureGet(ctx, "acme", "ex1")
		if err != nil {
			t.Fatal(err)
		}
		return e.FluidDesign
	}
	if got := design(); got != nil {
		t.Fatalf("a new exposure has a design %q, want none", *got)
	}
	tree, data := str(`{"rev":1,"root":{"id":"s","type":"screen"}}`), str(`{"rev":1,"values":{}}`)
	if ok, err := s.WorkspaceExposureSetTree(ctx, "acme", "ex1", nil, tree); err != nil || !ok {
		t.Fatalf("tree = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetData(ctx, "acme", "ex1", nil, data); err != nil || !ok {
		t.Fatalf("data = %v, %v", ok, err)
	}
	d1, d2 := str(`{"rev":1,"system":"paper","theme":"auto"}`), str(`{"rev":2,"system":"paper","theme":"dark"}`)
	if ok, err := s.WorkspaceExposureSetDesign(ctx, "acme", "ex1", d1, d2); err != nil || ok {
		t.Fatalf("a write against a design that is not there = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetDesign(ctx, "acme", "ex1", nil, d1); err != nil || !ok {
		t.Fatalf("the first design = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetDesign(ctx, "other", "ex1", d1, d2); err != nil || ok {
		t.Fatalf("another tenant's write = %v, %v; want false", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetDesign(ctx, "acme", "ex1", d1, d2); err != nil || !ok {
		t.Fatalf("the next revision = %v, %v", ok, err)
	}
	if ok, err := s.WorkspaceExposureSetDesign(ctx, "acme", "ex1", d1, d1); err != nil || ok {
		t.Fatalf("a write against a stale revision = %v, %v; want false", ok, err)
	}
	if got := design(); got == nil || *got != *d2 {
		t.Fatalf("design = %v, want revision 2", got)
	}
	gotTree, gotData := exposureFluid(t, s, "acme", "ex1")
	if gotTree == nil || *gotTree != *tree || gotData == nil || *gotData != *data {
		t.Fatalf("design writes moved the tree %v or the data %v", gotTree, gotData)
	}
	list, err := s.WorkspaceExposureListByWorkspace(ctx, "acme", "ws1")
	if err != nil || len(list) != 1 || list[0].FluidDesign == nil || *list[0].FluidDesign != *d2 {
		t.Fatalf("the list does not carry the design: %+v, %v", list, err)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", store.WorkspaceExposureClosedUnexposed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetDesign(ctx, "acme", "ex1", d2, d1); err != nil || ok {
		t.Fatalf("a closed page's design was written: %v, %v", ok, err)
	}
}
