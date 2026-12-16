package snapshot

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH D31: a parked persistent surface travels with its durable
// workspace's row and is restored parked, its members and copies with it.
func TestSnapshotWorkspaces_AParkedSurfaceTravelsWithItsDurableRow(t *testing.T) {
	w, closeSrc := newWSSource(t)
	defer closeSrc()
	ctx := context.Background()
	w.add(t, store.WorkspaceRow{ID: "ws_board", Name: "board", Lifetime: store.WorkspaceLifetimeDurable, OwnerRunID: w.ended}, store.WorkspaceReady)
	const id = "0123456789abcdef01234567"
	held := store.WorkspaceExposure{ID: id, TenantID: "acme", UserID: "alice", WorkspaceID: "ws_board", Port: 8790,
		Kind: store.WorkspaceExposurePage, Title: "Board", RunID: w.ended, WorkspaceName: "board"}
	if _, err := w.st.WorkspaceExposureCreate(ctx, held, 2); err != nil {
		t.Fatal(err)
	}
	tree := `{"rev":2,"root":{"id":"s","type":"stack","children":[{"id":"pic","type":"image","file":"pics/a.png","alt":"a"}]}}`
	rec := `{"agent":"planner","on_event":"queue","persisted_at":"2026-12-16T10:00:00Z","persisted_by":"run x"}`
	for _, step := range []func() (bool, error){
		func() (bool, error) { return w.st.WorkspaceExposureSetTree(ctx, "acme", id, nil, &tree) },
		func() (bool, error) { return w.st.WorkspaceExposureSetPersist(ctx, "acme", id, nil, &rec, 0) },
		func() (bool, error) { return w.st.WorkspaceExposurePark(ctx, "acme", id, w.ended, rec, time.Now()) },
	} {
		if ok, err := step(); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if err := w.st.WorkspaceExposureMemberPut(ctx, "acme", id, []store.WorkspaceExposureMember{{Kind: store.WorkspaceMemberUser,
		MemberID: "bob", Role: store.WorkspaceRoleParticipant, GrantedByKind: "person", GrantedBy: "alice"}}, false, 8, false); err != nil {
		t.Fatal(err)
	}
	if err := w.st.WorkspaceExposureAssetsPut(ctx, "acme", id, []store.WorkspaceExposureAsset{
		{Path: "pics/a.png", SHA256: "aa", MediaType: "image/png", Bytes: []byte("PNG")}}); err != nil {
		t.Fatal(err)
	}
	dst, closeDst := newTestStore(t)
	defer closeDst()
	res, _ := restoreInto(t, w.st, dst, workspaceRestoreOptions())
	e, err := dst.WorkspaceExposureGet(ctx, "acme", id)
	if err != nil {
		t.Fatalf("the parked surface was not restored: %v (warnings %v)", err, res.Warnings)
	}
	if !e.Live() || !e.Parked() || e.RunID != "" || e.FluidTree == nil || *e.FluidTree != tree || e.Persist == nil {
		t.Fatalf("restored surface = %+v; want parked with its tree and record", e)
	}
	if ms, err := dst.WorkspaceExposureMemberList(ctx, "acme", id); err != nil || len(ms) != 1 || ms[0].MemberID != "bob" {
		t.Fatalf("restored members = %+v, %v", ms, err)
	}
	if a, err := dst.WorkspaceExposureAssetGet(ctx, "acme", id, "pics/a.png"); err != nil || string(a.Bytes) != "PNG" {
		t.Fatalf("restored copy = %+v, %v", a, err)
	}
}

// An entry naming a copy its tree does not name is refused whole.
func TestSnapshotWorkspaces_ASurfaceEntryOutsideItsTreeIsRefused(t *testing.T) {
	s := &WorkspaceSurfaceEntry{ExposureID: "0123456789abcdef01234567", Kind: store.WorkspaceExposurePage,
		Tree:    `{"rev":1,"root":{"id":"s","type":"stack"}}`,
		Persist: `{"agent":"planner","on_event":"queue"}`,
		Assets:  []WorkspaceSurfaceAssetEntry{{Path: "secrets/key.png", Bytes: []byte("x")}}}
	if err := CheckWorkspaceSurfaceEntry(s); err == nil {
		t.Fatal("an asset the tree does not name was taken")
	}
}
