package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The owner-gone rules (security review of RFC IH P4a): a page's owner is
// gone once a deletion mark of their subject is at or after the page's
// origin, whatever row exists now; a run that outlived its user's deletion
// opens and keeps no page; every live page is held to it, not only parked
// ones. Each test failed before.

// recreateAlice makes alice again after her delete.
func recreateAlice(t *testing.T, p *persistFixture) {
	t.Helper()
	if err := p.st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant",
		Status: "active", CreatedAt: time.Now().Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
}

// A run that outlived its user's deletion opens and keeps no page, even
// once a user is made again under the subject.
func TestSurfaceOwnerRules_RunThatOutlivedItsUserIsRefusedEvenIfRecreated(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	deleteAlice(t, p)
	recreateAlice(t, p)
	if _, err := p.m.Expose(context.Background(), p.o, "board", 8000, "More", "", 0); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("expose by a run that outlived its user = %v; want ErrOwnerGone", err)
	}
	if _, err := p.m.PersistSurface(context.Background(), p.o, p.r, p.e, persistAgent, "", false); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("persist by a run that outlived its user = %v; want ErrOwnerGone", err)
	}
}

// A live page, not persistent, of a deleted owner closes at its next
// admission.
func TestSurfaceOwnerRules_LivePageOfADeletedOwnerClosesAtAdmission(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	deleteAlice(t, p)
	if _, _, err := p.m.OpenExposure(context.Background(), "acme", "alice", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("a live page after its owner's delete = %v; want not found", err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceOwnerGone {
		t.Fatalf("the page = %+v; want closed owner_gone", e)
	}
}

// The sweep closes run-held pages whose owner was deleted.
func TestSurfaceOwnerRules_SweepClosesRunHeldPagesOfADeletedOwner(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	deleteAlice(t, p)
	if _, err := p.m.SweepExposures(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceOwnerGone {
		t.Fatalf("a run-held page after the sweep = %+v; want closed owner_gone", e)
	}
}

// deletingStore deletes alice right after a page's insert, as a delete
// racing the expose would.
type deletingStore struct {
	Store
	users store.Store
}

func (s deletingStore) WorkspaceExposureCreate(ctx context.Context, row store.WorkspaceExposure, max int) (store.WorkspaceExposure, error) {
	e, err := s.Store.WorkspaceExposureCreate(ctx, row, max)
	if err == nil {
		_, err = s.users.UserDelete(ctx, row.TenantID, row.UserID)
	}
	return e, err
}

// A delete that lands between the expose's check and its insert closes
// the new page: the expose is refused.
func TestSurfaceOwnerRules_DeleteRacingTheExposeClosesTheNewPage(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	p.m.store = deletingStore{Store: p.st, users: p.st}
	if _, err := p.m.Expose(context.Background(), p.o, "board", 8000, "More", "", 0); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("expose raced by its user's delete = %v; want ErrOwnerGone", err)
	}
	live, err := p.st.WorkspaceExposureListByWorkspace(context.Background(), "acme", p.r.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range live {
		if e.Port == 8000 {
			t.Fatalf("the raced page stayed live: %+v", e)
		}
	}
}
