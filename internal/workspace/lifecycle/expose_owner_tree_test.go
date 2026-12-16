package lifecycle

import (
	"context"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// More owner-gone edges (security review of RFC IH P4a): the spawn tree's
// root decides whether a run outlived its user, the adoption and a durable
// open are gated too, the post-insert check survives a cancelled request,
// and a page left behind by such a run is caught. Each test failed before.

// A sub-agent spawned after its user's deletion, under a root that started
// before it, outlived its user: the root's start decides.
func TestSurfaceOwnerTree_SubAgentUnderAnOldRootOutlivedItsUser(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	deleteAlice(t, p)
	recreateAlice(t, p)
	child := p.run(t, "alice")
	child.RootRunID = p.o.RunID
	if outlived, err := p.m.runOutlivedUser(context.Background(), child); err != nil || !outlived {
		t.Fatalf("a sub-agent under a root older than the delete = %v, %v; want outlived", outlived, err)
	}
}

// A mark with no user row made after it refuses even a run that started
// after the delete.
func TestSurfaceOwnerTree_MarkWithNoNewerRowRefusesAnyRun(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	deleteAlice(t, p)
	late := p.run(t, "alice")
	if outlived, err := p.m.runOutlivedUser(context.Background(), late); err != nil || !outlived {
		t.Fatalf("a run of a deleted, never re-made user = %v, %v; want refused", outlived, err)
	}
}

// A run that outlived its user neither adopts nor opens the durable
// workspace, even once a user is made again under the subject.
func TestSurfaceOwnerTree_OutlivingRunNeitherAdoptsNorOpensDurable(t *testing.T) {
	p := newPersistFixtureWith(t, true, true)
	ctx := context.Background()
	p.endRun(t, p.o)
	o2 := p.run(t, "alice")
	r2 := p.openBoard(t, o2)
	o3 := p.run(t, "alice")
	deleteAlice(t, p)
	recreateAlice(t, p)
	if _, err := p.m.AdoptSurface(ctx, o2, r2, persistAgent); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("adopt by a run that outlived its user = %v; want ErrOwnerGone", err)
	}
	p.finish(t, o2.RunID, store.RunCompleted)
	if _, err := p.m.Open(ctx, o3, OpenRequest{Name: "board", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable}); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("a durable open by a run that outlived its user = %v; want ErrOwnerGone", err)
	}
}

// A page made after the delete by a run that outlived its user (one that
// slipped past the expose) is caught at admission: its run's root started
// before the mark.
func TestSurfaceOwnerTree_PageLeftBehindByAnOutlivingRunIsCaught(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	ctx := context.Background()
	deleteAlice(t, p)
	recreateAlice(t, p)
	e, err := p.st.WorkspaceExposureCreate(ctx, store.WorkspaceExposure{ID: "aaaaaaaaaaaaaaaaaaaaaaaa", TenantID: "acme", UserID: "alice",
		WorkspaceID: p.r.ID, Port: 8001, Kind: store.WorkspaceExposurePage, RunID: p.o.RunID, WorkspaceName: "board"}, 8)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.m.OpenExposure(ctx, "acme", "alice", e.ID); !errors.Is(err, ErrExposureNotFound) {
		t.Fatalf("a page left behind by an outliving run = %v; want not found", err)
	}
}

// cancellingStore cancels the request's context right after a page's
// insert, after deleting its user, as a client hanging up during a racing
// delete would.
type cancellingStore struct {
	Store
	users  store.Store
	cancel context.CancelFunc
}

func (s cancellingStore) WorkspaceExposureCreate(ctx context.Context, row store.WorkspaceExposure, max int) (store.WorkspaceExposure, error) {
	e, err := s.Store.WorkspaceExposureCreate(ctx, row, max)
	if err == nil {
		_, err = s.users.UserDelete(ctx, row.TenantID, row.UserID)
		s.cancel()
	}
	return e, err
}

// The post-insert check and its close run past a cancelled request: the
// raced page never stays live.
func TestSurfaceOwnerTree_PostInsertCheckSurvivesACancelledRequest(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.m.store = cancellingStore{Store: p.st, users: p.st, cancel: cancel}
	if _, err := p.m.Expose(ctx, p.o, "board", 8000, "More", "", 0); err == nil {
		t.Fatal("an expose raced by its user's delete succeeded")
	}
	live, err := p.st.WorkspaceExposureListByWorkspace(context.Background(), "acme", p.r.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range live {
		if e.Port == 8000 {
			t.Fatalf("the raced page stayed live under a cancelled request: %+v", e)
		}
	}
}
