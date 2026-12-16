package snapshot

import (
	"context"
	"strings"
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
	// A run entry a park could not remove is left out at capture (D29).
	if err := w.st.WorkspaceExposureMemberPut(ctx, "acme", id, []store.WorkspaceExposureMember{{Kind: store.WorkspaceMemberRun,
		MemberID: "run_helper", Role: store.WorkspaceRoleParticipant, GrantedByKind: "run", GrantedBy: w.ended}}, false, 8, false); err != nil {
		t.Fatal(err)
	}
	if err := w.st.WorkspaceExposureAssetsPut(ctx, "acme", id, []store.WorkspaceExposureAsset{
		{Path: "pics/a.png", SHA256: sum([]byte("PNG")), MediaType: "image/png", Bytes: []byte("PNG")}}); err != nil {
		t.Fatal(err)
	}
	dst, closeDst := newTestStore(t)
	defer closeDst()
	opts := workspaceRestoreOptions()
	opts.SurfaceMembers = sharingOn(false)
	res, _ := restoreInto(t, w.st, dst, opts)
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
	for _, w := range res.Warnings {
		if strings.Contains(w, "run_helper") {
			t.Fatalf("a run member was captured: %q", w)
		}
	}
	if a, err := dst.WorkspaceExposureAssetGet(ctx, "acme", id, "pics/a.png"); err != nil || string(a.Bytes) != "PNG" {
		t.Fatalf("restored copy = %+v, %v", a, err)
	}
}

// An entry with a tree or record that does not read is refused whole.
func TestSnapshotWorkspaces_ASurfaceEntryThatDoesNotReadIsRefused(t *testing.T) {
	for _, s := range []*WorkspaceSurfaceEntry{
		{ExposureID: "0123456789abcdef01234567", Kind: store.WorkspaceExposurePage, Tree: `{"rev":1}`, Persist: `{}`},
		{ExposureID: "../../x", Kind: store.WorkspaceExposurePage, Tree: `{"rev":1,"root":{"id":"s","type":"stack"}}`, Persist: `{"agent":"p"}`},
		{ExposureID: "0123456789abcdef01234567", Kind: store.WorkspaceExposurePage, Tree: `not json`, Persist: `{"agent":"p"}`},
	} {
		if err := CheckWorkspaceSurfaceEntry(s); err == nil {
			t.Errorf("entry %+v was taken", s)
		}
	}
}
