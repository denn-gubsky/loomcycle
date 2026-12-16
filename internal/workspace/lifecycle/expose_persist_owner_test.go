package lifecycle

import (
	"context"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The second review of RFC IH P4a's owner check: a read fault, or a row
// deleted before the surface was made persistent, must not read as "this
// deployment keeps no user rows". Each test failed before the fix.

// faultyUsers fails every user read, as a store fault would.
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

// The owner had a row when the page opened and it is gone before the
// persist: the persist is refused.
func TestSurfacePersist_OwnerRowDeletedBeforePersistRefused(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	if !p.e.OwnerRow {
		t.Fatal("the exposure did not record its owner's row at creation")
	}
	if _, err := p.st.UserDelete(context.Background(), "acme", "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.m.PersistSurface(context.Background(), p.o, p.r, p.e, persistAgent, "", false); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("persist after the owner's row went = %v; want ErrOwnerGone", err)
	}
}

// The owner's row is gone before the park: the surface closes owner_gone
// instead of parking.
func TestSurfacePark_OwnerRowDeletedBeforeParkCloses(t *testing.T) {
	p := newPersistFixtureWith(t, true, true)
	if _, err := p.st.UserDelete(context.Background(), "acme", "alice"); err != nil {
		t.Fatal(err)
	}
	p.endRun(t, p.o)
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceOwnerGone {
		t.Fatalf("after a park with the owner's row gone = %+v; want closed owner_gone", e)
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
