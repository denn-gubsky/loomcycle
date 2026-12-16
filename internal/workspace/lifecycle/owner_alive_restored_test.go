package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// restoreAlice brings alice's row back as a snapshot restore does: with the
// CreatedAt she had before her delete, older than its mark.
func restoreAlice(t *testing.T, p *persistFixture) {
	t.Helper()
	if err := p.st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant",
		Status: "active", CreatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
}

// A user restored (or made again) after a delete is not locked out: a NEW
// run of theirs opens, exposes, persists and adopts, while the run and the
// surfaces from before the delete stay refused. The restored row carries
// the old CreatedAt, so a gate that compares it with the mark refused every
// later run for good.
func TestOwnerAlive_RestoredUsersNewRunOpensExposesPersistsAndAdopts(t *testing.T) {
	p := newPersistFixtureWith(t, true, true)
	ctx := context.Background()
	p.endRun(t, p.o)
	deleteAlice(t, p)
	restoreAlice(t, p)

	// The old surface and a run from before the delete stay refused.
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("the surface from before the delete = %v; want not found", err)
	}
	if err := p.m.ownerAlive(ctx, p.o); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("the run from before the delete = %v; want ErrOwnerGone", err)
	}

	o2 := p.run(t, "alice")
	r2, err := p.m.Open(ctx, o2, OpenRequest{Name: "notes", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable})
	if err != nil {
		t.Fatalf("open by a new run of the restored user: %v", err)
	}
	e2, err := p.m.Expose(ctx, o2, "notes", 8791, "Notes", "", 0)
	if err != nil {
		t.Fatalf("expose by a new run of the restored user: %v", err)
	}
	tree := persistTree
	if ok, err := p.st.WorkspaceExposureSetTree(ctx, "acme", e2.ID, nil, &tree); err != nil || !ok {
		t.Fatalf("set tree = %v, %v", ok, err)
	}
	e2.FluidTree = &tree
	if r2, err = p.m.SetChannels(ctx, r2, surfaceDecl(t)); err != nil {
		t.Fatalf("declare: %v", err)
	}
	if _, err := p.m.PersistSurface(ctx, o2, r2, e2, persistAgent, "", false); err != nil {
		t.Fatalf("persist by a new run of the restored user: %v", err)
	}
	p.endRun(t, o2)
	if e, _ := p.st.WorkspaceExposureGet(ctx, "acme", e2.ID); !e.Live() || !e.Parked() {
		t.Fatalf("the new surface after its run = %+v; want parked", e)
	}
	o3 := p.run(t, "alice")
	r3, err := p.m.Open(ctx, o3, OpenRequest{Name: "notes", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	a, err := p.m.AdoptSurface(ctx, o3, r3, persistAgent)
	if err != nil {
		t.Fatalf("adopt by a new run of the restored user: %v", err)
	}
	if a.Exposure.ID != e2.ID || a.Exposure.Parked() || a.Exposure.RunID != o3.RunID {
		t.Fatalf("adopted = %+v", a.Exposure)
	}
}
