package lifecycle

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// countingUsers counts the owner reads a page admission makes.
type countingUsers struct {
	Store
	marks, rows atomic.Int64
}

func (c *countingUsers) UserLastDeletedAt(ctx context.Context, tenantID, subject string) (time.Time, bool, error) {
	c.marks.Add(1)
	return c.Store.UserLastDeletedAt(ctx, tenantID, subject)
}

func (c *countingUsers) UserGet(ctx context.Context, tenantID, subject string) (store.UserRow, error) {
	c.rows.Add(1)
	return c.Store.UserGet(ctx, tenantID, subject)
}

// A page in use looks its owner's deletion mark up at most every
// markRecheck, and reads the owner's row on every admission.
func TestSurfaceOwnerCache_AdmissionReusesOnlyTheMarkLookup(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	ctx := context.Background()
	c := &countingUsers{Store: p.st}
	p.m.store = c
	for range 3 {
		if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n := c.marks.Load(); n != 1 {
		t.Errorf("three admissions looked the mark up %d times; want once", n)
	}
	if n := c.rows.Load(); n < 3 {
		t.Errorf("three admissions read the owner's row %d times; want every time", n)
	}
}

// A deletion on this replica drops the cache: once the user delete has
// written its mark and closed the user's pages, no admission serves a page
// on a mark lookup from before.
func TestSurfaceOwnerCache_DeletionHereDropsACachedLookup(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	ctx := context.Background()
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID); err != nil {
		t.Fatal(err)
	}
	// Made again at once, so only the mark decides: the page came before it.
	deleteAlice(t, p)
	recreateAlice(t, p)
	// The delete's close of the user's pages drops the cache. Called here
	// for another subject, so that this page stays live and only the cache
	// decides what the next admission sees.
	if err := p.m.CloseUserSurfaces(ctx, "acme", "someone-else"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("admission after the deletion here = %v; want not found", err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != store.WorkspaceExposureClosedOwnerGone {
		t.Fatalf("the page after its owner's delete = %+v; want closed owner_gone", e)
	}
}

// A disabled owner's page is refused at its next admission, whatever the
// cache holds: the row's status is never cached.
func TestSurfaceOwnerCache_DisabledOwnerRefusedAtNextAdmission(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	ctx := context.Background()
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID); err != nil {
		t.Fatal(err)
	}
	disabled := "disabled"
	if err := p.st.UserUpdate(ctx, "acme", "alice", store.UserPatch{Status: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("admission after the owner was disabled = %v; want not found", err)
	}
}

// An owner erased with no durable workspace (so no EraseDurable here) has
// their page refused at once: the tombstone is read on every admission.
func TestSurfaceOwnerCache_ErasedOwnerRefusedAtOnce(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	ctx := context.Background()
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.st.UserErase(ctx, "acme", "alice", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("admission after the owner was erased = %v; want not found", err)
	}
}
