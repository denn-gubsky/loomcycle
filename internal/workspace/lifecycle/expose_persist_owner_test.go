package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The owner check of a persistent surface, as the security review of RFC
// IH P4a tightened it: a read fault is never taken for "no row", and a
// deleted user is told by the deletion's mark, never inferred from a
// missing row. Each test failed before its fix.

// faultyUsers fails every user row read, as a store fault would.
type faultyUsers struct {
	Store
}

var errUserRead = errors.New("user store unavailable")

func (faultyUsers) UserGet(context.Context, string, string) (store.UserRow, error) {
	return store.UserRow{}, errUserRead
}

func TestSurfacePersist_OwnerReadFaultRefusesPersist(t *testing.T) {
	p := newPersistFixtureWith(t, false, false)
	p.m.store = faultyUsers{Store: p.st}
	if _, err := p.m.PersistSurface(context.Background(), p.o, p.r, p.e, persistAgent, "", false); err == nil {
		t.Fatal("persist went ahead while the owner could not be read")
	}
}

// A park that cannot read its owner closes the surface rather than keep it.
func TestSurfacePark_OwnerReadFaultClosesInsteadOfParking(t *testing.T) {
	p := newPersistFixture(t)
	p.m.store = faultyUsers{Store: p.st}
	p.endRun(t, p.o)
	if e := p.row(t); e.Live() {
		t.Fatalf("after a park that could not read its owner = %+v; want closed", e)
	}
}

func deleteAlice(t *testing.T, p *persistFixture) {
	t.Helper()
	if ok, err := p.st.UserDelete(context.Background(), "acme", "alice"); err != nil || !ok {
		t.Fatalf("delete alice = %v, %v", ok, err)
	}
}

// A run still live after its user was deleted shows no new page and keeps
// none past itself: the expose and the persist are refused.
func TestSurfaceOwnerDeleted_LiveRunExposesAndPersistsNothing(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	deleteAlice(t, p)
	if _, err := p.m.Expose(context.Background(), p.o, "board", 8000, "More", "", 0); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("expose by a deleted user's live run = %v; want ErrOwnerGone", err)
	}
	if _, err := p.m.PersistSurface(context.Background(), p.o, p.r, p.e, persistAgent, "", false); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("persist by a deleted user's live run = %v; want ErrOwnerGone", err)
	}
}

// A persistent surface whose user was deleted while its run was live
// closes owner_gone at the run's end instead of parking.
func TestSurfaceOwnerDeleted_ParkClosesOwnerGone(t *testing.T) {
	p := newPersistFixtureWith(t, true, true)
	deleteAlice(t, p)
	p.endRun(t, p.o)
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceOwnerGone {
		t.Fatalf("after the run of a deleted user = %+v; want closed owner_gone", e)
	}
}

// A parked surface whose user was deleted is never adopted, and closes.
func TestSurfaceOwnerDeleted_AdoptRefusedAndCloses(t *testing.T) {
	p := newPersistFixtureWith(t, true, true)
	p.endRun(t, p.o)
	o2 := p.run(t, "alice")
	r2 := p.openBoard(t, o2)
	deleteAlice(t, p)
	if _, err := p.m.AdoptSurface(context.Background(), o2, r2, persistAgent); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("adopt after the owner's delete = %v; want ErrOwnerGone", err)
	}
	// Refused before it touched the row; the next admission closes it.
	if _, _, err := p.m.OpenExposure(context.Background(), "acme", "alice", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("the surface after its owner's delete = %v; want not found", err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceOwnerGone {
		t.Fatalf("after the refused adoption = %+v; want closed owner_gone", e)
	}
}

// A user made again under the same subject does not bring the old one's
// parked surfaces back; a page they open afresh is theirs.
func TestSurfaceOwnerDeleted_RecreatedUserDoesNotRevive(t *testing.T) {
	p := newPersistFixtureWith(t, true, true)
	p.endRun(t, p.o)
	deleteAlice(t, p)
	if err := p.st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant",
		Status: "active", CreatedAt: time.Now().Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.m.OpenExposure(context.Background(), "acme", "alice", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("the old surface after the user was made again = %v; want not found", err)
	}
	o2 := p.run(t, "alice")
	p.openBoard(t, o2)
	if _, err := p.m.Expose(context.Background(), o2, "board", 8000, "New", "", 0); err != nil {
		t.Fatalf("a page of the user made again: %v", err)
	}
}

// The user delete closes every live page of the user, not only the
// persistent ones.
func TestSurfaceClose_UserDeleteClosesEveryLivePage(t *testing.T) {
	p := newPersistFixtureWith(t, false, false)
	if err := p.m.CloseUserSurfaces(context.Background(), "acme", "alice"); err != nil {
		t.Fatal(err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceOwnerGone {
		t.Fatalf("a page after its user's delete = %+v; want closed owner_gone", e)
	}
}

// D28 closes a page whose owner is disabled; a pending owner (awaiting an
// operator's approval) is not disabled, so their pages stay open, through
// an admission and a sweep alike.
func TestSurfaceClose_PendingOwnerKeepsPages(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	share(t, p.fixture, p.o, p.e.ID, MemberEntry{Kind: store.WorkspaceMemberUser, ID: "bob", Role: store.WorkspaceRoleViewer})
	p.endRun(t, p.o)
	if err := p.st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: store.UserStatusPending, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.m.OpenExposureAs(ctx, "acme", "bob", p.e.ID); err != nil {
		t.Fatalf("a member's admission with the owner pending = %v; want admitted", err)
	}
	if _, err := p.m.SweepExposures(ctx); err != nil {
		t.Fatal(err)
	}
	if e := p.row(t); !e.Live() {
		t.Fatalf("after the sweep = %+v; want a pending owner's page kept", e)
	}
}
