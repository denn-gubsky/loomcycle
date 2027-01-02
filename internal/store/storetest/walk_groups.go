package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RunWalkGroups is the contract of store.WalkGroupStore (RFC JR).
func RunWalkGroups(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"CRUDAndUse", testWalkGroupCRUD},
		{"QueuesFirstComeFirstServed", testWalkGroupFIFO},
		{"HoldsTheLimitUnderConcurrentStarts", testWalkGroupConcurrent},
		{"ConcurrentClaimsStartOne", testWalkGroupConcurrentClaims},
		{"Refusals", testWalkGroupRefusals},
		{"OneWalkPerChunk", testWalkGroupChunk},
		{"KeepsItsIdempotencyKey", testWalkGroupIdempotency},
		{"RestoredPlacesAndGroups", testWalkGroupRestore},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			c.fn(t, s)
		})
	}
}

const wgTenant = "acme"

func wgPut(t *testing.T, s store.Store, name string, n int) {
	t.Helper()
	if err := s.WalkGroupPut(context.Background(), store.WalkGroupRow{TenantID: wgTenant, Name: name, MaxRunning: n, UpdatedBy: "op"}); err != nil {
		t.Fatalf("WalkGroupPut: %v", err)
	}
}

func wgCreate(s store.Store, user string, req store.WalkPlaceRequest, id store.RunIdentity) (store.WalkPlaced, error) {
	id.TenantID, id.UserID, id.AgentID = wgTenant, user, "team:t"
	return s.CreateWalkInGroup(context.Background(), id, req)
}

func wgMust(t *testing.T, s store.Store, user string, req store.WalkPlaceRequest) store.WalkPlaced {
	t.Helper()
	p, err := wgCreate(s, user, req, store.RunIdentity{ReplicaID: ""})
	if err != nil {
		t.Fatalf("CreateWalkInGroup: %v", err)
	}
	return p
}

func wgFinish(t *testing.T, s store.Store, runID string) {
	t.Helper()
	if err := s.FinishRun(context.Background(), runID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
}

func testWalkGroupCRUD(t *testing.T, s store.Store) {
	ctx := context.Background()
	wgPut(t, s, "factory/lights", 2)
	wgPut(t, s, "factory/lights", 3)
	if err := s.WalkGroupPut(ctx, store.WalkGroupRow{TenantID: "other", Name: "x", MaxRunning: 1}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []store.WalkGroupRow{{Name: "a b", MaxRunning: 1}, {Name: "", MaxRunning: 1}, {Name: "a"}, {Name: "a", MaxRunning: 1001}} {
		if err := s.WalkGroupPut(ctx, bad); err == nil {
			t.Errorf("WalkGroupPut(%+v) was accepted", bad)
		}
	}
	g, err := s.WalkGroupGet(ctx, wgTenant, "factory/lights")
	if err != nil || g.MaxRunning != 3 || g.UpdatedBy != "op" || g.UpdatedAt.IsZero() || g.Running+g.Queued != 0 {
		t.Fatalf("WalkGroupGet = %+v, %v", g, err)
	}
	if mine, err := s.WalkGroupList(ctx, wgTenant, false); err != nil || len(mine) != 1 {
		t.Errorf("own tenant's groups = %+v, %v; want 1", mine, err)
	}
	if all, err := s.WalkGroupList(ctx, "", true); err != nil || len(all) != 2 {
		t.Errorf("every tenant's groups = %+v, %v; want 2", all, err)
	}
	var nf *store.ErrNotFound
	if _, err := s.WalkGroupGet(ctx, "other", "factory/lights"); !errors.As(err, &nf) {
		t.Errorf("another tenant's group = %v, want not found", err)
	}

	p := wgMust(t, s, "ann", store.WalkPlaceRequest{Group: "factory/lights"})
	if g, _ := s.WalkGroupGet(ctx, wgTenant, "factory/lights"); g.Running != 1 {
		t.Errorf("running = %d, want 1", g.Running)
	}
	if err := s.WalkGroupDelete(ctx, wgTenant, "factory/lights"); !errors.Is(err, store.ErrWalkGroupInUse) {
		t.Errorf("delete of a group in use = %v, want ErrWalkGroupInUse", err)
	}
	wgFinish(t, s, p.Run.ID)
	if err := s.WalkGroupDelete(ctx, wgTenant, "factory/lights"); err != nil {
		t.Errorf("delete of an idle group: %v", err)
	}
	if err := s.WalkGroupDelete(ctx, wgTenant, "factory/lights"); !errors.As(err, &nf) {
		t.Errorf("second delete = %v, want not found", err)
	}
}

func testWalkGroupFIFO(t *testing.T, s store.Store) {
	ctx := context.Background()
	wgPut(t, s, "g", 1)
	req := store.WalkPlaceRequest{Group: "g", MaxQueued: 10, Input: json.RawMessage(`{"v":1}`)}
	first := wgMust(t, s, "ann", req)
	second, third := wgMust(t, s, "bob", req), wgMust(t, s, "cyd", req)
	if first.Run.Status != store.RunRunning || second.Run.Status != store.RunQueued || second.Position != 1 || third.Position != 2 {
		t.Fatalf("placed %s, %s at %d, %s at %d", first.Run.Status, second.Run.Status, second.Position, third.Run.Status, third.Position)
	}
	if heads, err := s.WalkQueueHeads(ctx); err != nil || len(heads) != 0 {
		t.Errorf("heads of a full group = %+v, %v; want none", heads, err)
	}
	if _, err := s.StartWalkInGroup(ctx, second.Run.ID, store.RunIdentity{}); !errors.Is(err, store.ErrWalkLimit) {
		t.Errorf("start with no room = %v, want ErrWalkLimit", err)
	}
	wgFinish(t, s, first.Run.ID)
	heads, err := s.WalkQueueHeads(ctx)
	if err != nil || len(heads) != 1 || heads[0].RunID != second.Run.ID || heads[0].Waited {
		t.Fatalf("heads = %+v, %v; want the second walk", heads, err)
	}
	if _, err := s.StartWalkInGroup(ctx, third.Run.ID, store.RunIdentity{}); !errors.Is(err, store.ErrWalkLimit) {
		t.Errorf("start out of turn = %v, want ErrWalkLimit", err)
	}
	// There is room, but a walk waits: a new one goes behind it.
	fourth := wgMust(t, s, "dee", req)
	if fourth.Run.Status != store.RunQueued || fourth.Position != 3 {
		t.Errorf("new walk = %s at %d, want queued at 3", fourth.Run.Status, fourth.Position)
	}
	started, err := s.StartWalkInGroup(ctx, second.Run.ID, store.RunIdentity{UserTier: "pro"})
	if err != nil || started.Status != store.RunRunning || started.UserTier != "pro" {
		t.Fatalf("start = %+v, %v", started, err)
	}
	if _, err := s.StartWalkInGroup(ctx, second.Run.ID, store.RunIdentity{}); !errors.Is(err, store.ErrRunNotQueued) {
		t.Errorf("second start = %v, want ErrRunNotQueued", err)
	}
	pos, err := s.WalkQueuePositions(ctx, []string{second.Run.ID, third.Run.ID, fourth.Run.ID, "none"})
	if err != nil || len(pos) != 2 || pos[third.Run.ID] != 1 || pos[fourth.Run.ID] != 2 {
		t.Errorf("positions = %v, %v", pos, err)
	}
	if err := s.EndQueuedRun(ctx, third.Run.ID, store.RunCancelled, "cancelled", ""); err != nil {
		t.Fatal(err)
	}
	// Raising the number makes room at once.
	wgPut(t, s, "g", 2)
	if heads, err := s.WalkQueueHeads(ctx); err != nil || len(heads) != 1 || heads[0].RunID != fourth.Run.ID {
		t.Errorf("heads after a cancel and a raise = %+v, %v; want the fourth walk", heads, err)
	}
	if _, ok, err := s.WalkPlaceGet(ctx, third.Run.ID); err != nil || ok {
		t.Errorf("place of an ended walk = %v, %v; want it deleted", ok, err)
	}
}

func testWalkGroupConcurrent(t *testing.T, s store.Store) {
	ctx := context.Background()
	wgPut(t, s, "g", 3)
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := range 12 {
		wg.Go(func() {
			_, err := wgCreate(s, fmt.Sprint("u", i), store.WalkPlaceRequest{Group: "g", MaxQueued: 100}, store.RunIdentity{})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("create: %v", err)
		}
	}
	if g, err := s.WalkGroupGet(ctx, wgTenant, "g"); err != nil || g.Running != 3 || g.Queued != 9 {
		t.Errorf("group = %d running, %d queued (%v); want 3 and 9", g.Running, g.Queued, err)
	}
}

func testWalkGroupConcurrentClaims(t *testing.T, s store.Store) {
	ctx := context.Background()
	wgPut(t, s, "g", 1)
	first := wgMust(t, s, "ann", store.WalkPlaceRequest{Group: "g", MaxQueued: 5})
	next := wgMust(t, s, "bob", store.WalkPlaceRequest{Group: "g", MaxQueued: 5})
	wgFinish(t, s, first.Run.ID)
	var wg sync.WaitGroup
	got := make(chan error, 6)
	for range 6 {
		wg.Go(func() {
			_, err := s.StartWalkInGroup(ctx, next.Run.ID, store.RunIdentity{})
			got <- err
		})
	}
	wg.Wait()
	close(got)
	started := 0
	for err := range got {
		switch {
		case err == nil:
			started++
		case !errors.Is(err, store.ErrRunNotQueued):
			t.Errorf("a losing claim = %v, want ErrRunNotQueued", err)
		}
	}
	if started != 1 {
		t.Errorf("%d claims started the walk, want 1", started)
	}
}

func testWalkGroupRefusals(t *testing.T, s store.Store) {
	ctx := context.Background()
	var nf *store.ErrNotFound
	if _, err := wgCreate(s, "ann", store.WalkPlaceRequest{Group: "none"}, store.RunIdentity{}); !errors.As(err, &nf) || nf.Kind != "walk_group" {
		t.Errorf("a missing group = %v, want walk_group not found", err)
	}
	wgPut(t, s, "g", 1)
	wgMust(t, s, "ann", store.WalkPlaceRequest{Group: "g"})
	if _, err := wgCreate(s, "bob", store.WalkPlaceRequest{Group: "g", MaxQueued: 1, Reject: true}, store.RunIdentity{}); !errors.Is(err, store.ErrWalkLimit) {
		t.Errorf("reject = %v, want ErrWalkLimit", err)
	}
	wgMust(t, s, "bob", store.WalkPlaceRequest{Group: "g", MaxQueued: 1, Waited: true})
	var full *store.WalkQueueFullError
	if _, err := wgCreate(s, "cyd", store.WalkPlaceRequest{Group: "g", MaxQueued: 1}, store.RunIdentity{}); !errors.As(err, &full) || full.Capacity != 1 || full.Queued != 1 {
		t.Errorf("full queue = %v, want WalkQueueFullError{1, 1}", err)
	}
	// A walk its caller's place depends on starts over the limit, and counts.
	over := wgMust(t, s, "dee", store.WalkPlaceRequest{Group: "g", StartNow: true})
	if over.Run.Status != store.RunRunning {
		t.Errorf("StartNow = %s, want running", over.Run.Status)
	}
	if g, _ := s.WalkGroupGet(ctx, wgTenant, "g"); g.Running != 2 || g.Queued != 1 {
		t.Errorf("group = %d running, %d queued; want 2 and 1 (a refusal creates nothing)", g.Running, g.Queued)
	}
}

func testWalkGroupChunk(t *testing.T, s store.Store) {
	wgPut(t, s, "g", 1)
	wgPut(t, s, "h", 1)
	on := func(group, scope string, anc ...string) store.WalkPlaceRequest {
		return store.WalkPlaceRequest{Group: group, MaxQueued: 9, ChunkScope: scope, ChunkID: "c1", Ancestors: anc}
	}
	first := wgMust(t, s, "ann", on("g", "tenant"))
	if p := wgMust(t, s, "bob", on("g", "tenant")); p.Holder != first.Run.ID || p.Run.ID != "" {
		t.Errorf("same chunk = %+v, want the first walk named and nothing created", p)
	}
	if p := wgMust(t, s, "bob", on("h", "tenant")); p.Holder != "" {
		t.Errorf("another group's walk was held back by %q", p.Holder)
	}
	if p := wgMust(t, s, "ann", on("g", "tenant", first.Run.ID)); p.Holder != "" {
		t.Errorf("a walk started inside the holder was held back by %q", p.Holder)
	}
	// In a user's own scope only that user's walks are compared.
	own := wgMust(t, s, "ann", on("g", "user"))
	if p := wgMust(t, s, "bob", on("g", "user")); p.Holder != "" {
		t.Errorf("another user's walk was held back by %q", p.Holder)
	}
	if p := wgMust(t, s, "ann", on("g", "user")); p.Holder != own.Run.ID {
		t.Errorf("holder = %q, want the waiting walk %q", p.Holder, own.Run.ID)
	}
}

func testWalkGroupIdempotency(t *testing.T, s store.Store) {
	ctx := context.Background()
	wgPut(t, s, "g", 1)
	wgMust(t, s, "ann", store.WalkPlaceRequest{Group: "g"})
	id := store.RunIdentity{IdempotencyKey: "k1", ReplicaID: "r1"}
	p, err := wgCreate(s, "ann", store.WalkPlaceRequest{Group: "g", MaxQueued: 5, Input: json.RawMessage(`{"a":1}`)}, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wgCreate(s, "ann", store.WalkPlaceRequest{Group: "g", MaxQueued: 5}, id); !errors.Is(err, store.ErrDuplicateIdempotencyKey) {
		t.Errorf("the same key again = %v, want ErrDuplicateIdempotencyKey", err)
	}
	if got, err := s.GetRun(ctx, p.Run.ID); err != nil || got.ReplicaID != "" {
		t.Errorf("replica of a stored walk = %q (%v), want none", got.ReplicaID, err)
	}
	if g, _ := s.WalkGroupGet(ctx, wgTenant, "g"); g.Queued != 1 {
		t.Errorf("queued = %d, want 1", g.Queued)
	}
}

func testWalkGroupRestore(t *testing.T, s store.Store) {
	ctx := context.Background()
	wgPut(t, s, "g", 4)
	if in, err := s.SnapshotRestoreWalkGroup(ctx, store.WalkGroupRow{TenantID: wgTenant, Name: "g", MaxRunning: 9}); err != nil || in {
		t.Errorf("restore over a live group = %v, %v; want it left alone", in, err)
	}
	if in, err := s.SnapshotRestoreWalkGroup(ctx, store.WalkGroupRow{TenantID: wgTenant, Name: "h", MaxRunning: 9}); err != nil || !in {
		t.Errorf("restore of a new group = %v, %v; want it inserted", in, err)
	}
	run := newQueuedRun(t, s, wgTenant, "ann", "team:t")
	want := store.WalkPlace{RunID: run.ID, TenantID: wgTenant, Group: "g", ChunkScope: "tenant", ChunkID: "c"}
	for range 2 { // the second is a re-restore
		if err := s.SnapshotRestoreWalkPlace(ctx, want); err != nil {
			t.Fatal(err)
		}
	}
	if got, ok, err := s.WalkPlaceGet(ctx, run.ID); err != nil || !ok || got != want {
		t.Errorf("place = %+v, %v, %v; want %+v", got, ok, err, want)
	}
	if heads, err := s.WalkQueueHeads(ctx); err != nil || len(heads) != 1 {
		t.Errorf("heads = %+v, %v; want the restored walk", heads, err)
	}
}
