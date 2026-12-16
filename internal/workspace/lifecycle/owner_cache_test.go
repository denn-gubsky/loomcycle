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
	marks atomic.Int64
}

func (c *countingUsers) UserLastDeletedAt(ctx context.Context, tenantID, subject string) (time.Time, bool, error) {
	c.marks.Add(1)
	return c.Store.UserLastDeletedAt(ctx, tenantID, subject)
}

// A page in use reads its owner at most every ownerRecheck: a second
// admission within it reads no deletion mark again.
func TestSurfaceOwnerCache_AdmissionReusesAPositiveCheck(t *testing.T) {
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
		t.Fatalf("three admissions read the owner %d times; want once", n)
	}
}

// A deletion on this replica drops the cache: once the user delete has
// written its mark and closed the user's pages, no admission serves a page
// on the positive read from before.
func TestSurfaceOwnerCache_DeletionHereDropsACachedPositive(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	ctx := context.Background()
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", p.e.ID); err != nil {
		t.Fatal(err)
	}
	// An admission that began before the mark: its positive read is cached.
	if gone, err := p.m.ownerGoneCached(ctx, p.row(t)); err != nil || gone {
		t.Fatalf("owner before the delete = %v, %v", gone, err)
	}
	deleteAlice(t, p)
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
