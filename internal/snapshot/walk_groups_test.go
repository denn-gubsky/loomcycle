package snapshot

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A group and a walk waiting in it for any replica come back; a walk one
// process waits for does not, since nothing on the target could start it.
func TestWalkGroups_TravelWithTheirStoredWaitingWalks(t *testing.T) {
	ctx := context.Background()
	src, closeSrc := newTestStore(t)
	defer closeSrc()
	dst, closeDst := newTestStore(t)
	defer closeDst()
	if err := src.WalkGroupPut(ctx, store.WalkGroupRow{TenantID: "acme", Name: "g", MaxRunning: 1, UpdatedBy: "op"}); err != nil {
		t.Fatal(err)
	}
	create := func(waited bool, chunk string) store.WalkPlaced {
		t.Helper()
		p, err := src.CreateWalkInGroup(ctx, store.RunIdentity{AgentID: "team:t", TenantID: "acme", UserID: "ann"},
			store.WalkPlaceRequest{Group: "g", MaxQueued: 9, Waited: waited, Input: json.RawMessage(`{"v":1}`), ChunkScope: "tenant", ChunkID: chunk})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	create(false, "c1") // runs
	waited, stored := create(true, "c2"), create(false, "c3")

	raw := mustCapture(t, src)
	for range 2 { // the second restore changes nothing
		if _, err := Restore(ctx, dst, raw, RestoreOptions{ReplicaID: "r9"}); err != nil {
			t.Fatal(err)
		}
	}
	if g, err := dst.WalkGroupGet(ctx, "acme", "g"); err != nil || g.MaxRunning != 1 || g.UpdatedBy != "op" || g.Queued != 1 || g.Running != 0 {
		t.Errorf("group = %+v, %v; want max 1, one waiting", g, err)
	}
	if _, err := dst.GetRun(ctx, waited.Run.ID); err == nil {
		t.Error("a walk one process waited for was restored")
	}
	place, ok, err := dst.WalkPlaceGet(ctx, stored.Run.ID)
	if err != nil || !ok || place.Group != "g" || place.ChunkID != "c3" || place.ChunkScope != "tenant" || place.Waited {
		t.Errorf("place = %+v, %v, %v", place, ok, err)
	}
	if run, err := dst.GetRun(ctx, stored.Run.ID); err != nil || run.Status != store.RunQueued || run.ReplicaID != "" {
		t.Errorf("restored walk = %s on %q, %v; want queued on no replica", run.Status, run.ReplicaID, err)
	}
}
