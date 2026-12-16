package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// The review of RFC IH P4a's first draft found three fail-open paths; each
// test here failed on that draft.

// An owner whose user row was deleted after the surface parked is gone: a
// deployment with no user rows is told apart by the record, which notes
// that the owner had one.
func TestSurfaceClose_DeletedOwnerClosesOwnerGone(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	if err := p.st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	share(t, p.fixture, p.o, p.e.ID, MemberEntry{Kind: store.WorkspaceMemberUser, ID: "bob", Role: store.WorkspaceRoleViewer})
	p.endRun(t, p.o)
	if _, err := p.st.UserDelete(ctx, "acme", "alice"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.m.OpenExposureAs(ctx, "acme", "bob", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("a member's admission after the owner's delete = %v; want not found", err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceOwnerGone {
		t.Fatalf("after the owner's delete = %+v; want closed owner_gone", e)
	}
}

// The user delete closes the user's persistent surfaces first, live or
// parked, owner_gone.
func TestSurfaceClose_UserDeleteClosesPersistentSurfaces(t *testing.T) {
	p := newPersistFixture(t)
	p.endRun(t, p.o)
	if err := p.m.CloseUserSurfaces(context.Background(), "acme", "alice"); err != nil {
		t.Fatal(err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceOwnerGone {
		t.Fatalf("after the user's surfaces closed = %+v; want closed owner_gone", e)
	}
}

// Another run of the user that empties the workspace's declaration never
// takes the parked surface's own channels with it.
func TestSurfaceParked_EmptyDeclarationKeepsItsChannels(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	events := wsspec.StoredName(p.r.ID, "events")
	seedWS(t, p.st, "acme", events)
	p.endRun(t, p.o)
	o2 := p.run(t, "alice")
	r2 := p.openBoard(t, o2)
	r2, err := p.m.SetChannels(ctx, r2, *decl("done"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.m.SetChannels(ctx, r2, store.WorkspaceChannels{}); err != nil {
		t.Fatal(err)
	}
	if !heldWS(t, p.st, "acme", events) {
		t.Fatal("an emptied declaration dropped the parked surface's queued events")
	}
}

// The adoption clears the feeds in its own write and hands their
// definitions back: none stays stored, to run, unless checked again.
func TestSurfaceAdopt_ClearsFeedsInTheAdoptWrite(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	feeds := `{"rev":1,"feeds":{"temp":{"channel":"weather","pick":"/t","into":"/t","source":{"channel":"weather","scope":"tenant"}}}}`
	if ok, err := p.st.WorkspaceExposureSetFeeds(ctx, "acme", p.e.ID, nil, &feeds); err != nil || !ok {
		t.Fatal(ok, err)
	}
	p.endRun(t, p.o)
	o2 := p.run(t, "alice")
	r2 := p.openBoard(t, o2)
	a, err := p.m.AdoptSurface(ctx, o2, r2, persistAgent)
	if err != nil {
		t.Fatal(err)
	}
	if a.Exposure.FluidFeeds != nil || p.row(t).FluidFeeds != nil {
		t.Fatal("the adoption left the feeds stored, live before any recheck")
	}
	if a.Feeds == nil || *a.Feeds != feeds {
		t.Fatalf("the adoption handed back feeds %v; want the parked definitions", a.Feeds)
	}
}

// The guard on a parked surface's channels holds with the expose switch
// off: no other run declares events or input and reads what members queued
// for the surface's own agent.
func TestSurfaceParked_ChannelGuardHoldsWithExposeOff(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	p.endRun(t, p.o)
	p.m.SetExpose(ExposeLimits{})
	o2 := p.run(t, "alice")
	r2 := p.openBoard(t, o2)
	if _, err := p.m.SetChannels(ctx, r2, surfaceDecl(t)); !errors.Is(err, ErrSurfaceChannelsParked) {
		t.Fatalf("declaring a parked surface's channels with expose off = %v; want ErrSurfaceChannelsParked", err)
	}
}
