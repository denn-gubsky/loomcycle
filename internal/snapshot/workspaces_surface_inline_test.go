package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// parkedSource is a source store with alice's durable workspace board and a
// parked persistent surface on it, every time of which is now.
func parkedSource(t *testing.T) (store.Store, string) {
	t.Helper()
	w, closeSrc := newWSSource(t)
	t.Cleanup(closeSrc)
	ctx := context.Background()
	w.add(t, store.WorkspaceRow{ID: "ws_board", Name: "board", Lifetime: store.WorkspaceLifetimeDurable, OwnerRunID: w.ended}, store.WorkspaceReady)
	const id = "0123456789abcdef01234567"
	held := store.WorkspaceExposure{ID: id, TenantID: "acme", UserID: "alice", WorkspaceID: "ws_board", Port: 8790,
		Kind: store.WorkspaceExposurePage, Title: "Board", RunID: w.ended, WorkspaceName: "board"}
	if _, err := w.st.WorkspaceExposureCreate(ctx, held, 2); err != nil {
		t.Fatal(err)
	}
	tree := `{"rev":1,"root":{"id":"s","type":"stack"}}`
	recb, _ := json.Marshal(store.WorkspaceSurfacePersist{Agent: "planner", OnEvent: store.SurfaceOnEventQueue, PersistedAt: time.Now().UTC(), PersistedBy: "run x"})
	rec := string(recb)
	for _, step := range []func() (bool, error){
		func() (bool, error) { return w.st.WorkspaceExposureSetTree(ctx, "acme", id, nil, &tree) },
		func() (bool, error) { return w.st.WorkspaceExposureSetPersist(ctx, "acme", id, nil, &rec, 0) },
		func() (bool, error) { return w.st.WorkspaceExposurePark(ctx, "acme", id, w.ended, rec, time.Now()) },
	} {
		if ok, err := step(); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	return w.st, id
}

// deletedAndRemade is a target on which alice was deleted, then made again.
func deletedAndRemade(t *testing.T) store.Store {
	t.Helper()
	ctx := context.Background()
	dst, closeDst := newTestStore(t)
	t.Cleanup(closeDst)
	alice := store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()}
	if err := dst.UserCreate(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if ok, err := dst.UserDelete(ctx, "acme", "alice"); err != nil || !ok {
		t.Fatalf("delete alice = %v, %v", ok, err)
	}
	alice.CreatedAt = time.Now()
	if err := dst.UserCreate(ctx, alice); err != nil {
		t.Fatal(err)
	}
	return dst
}

// An inline envelope's created_at is the file's word: a forged one later
// than the target's deletion mark must not vouch for the surface's times.
// With no capture time the target recorded, a parked surface whose owner
// has any deletion mark here is not restored.
func TestSnapshotSurface_InlineEnvelopeWithAForgedTimeRestoresNoSurfaceOfADeletedOwner(t *testing.T) {
	ctx := context.Background()
	dst := deletedAndRemade(t)
	src, id := parkedSource(t)
	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The envelope says it was captured later still; the checksum covers
	// only the sections, so the forgery passes it.
	var env map[string]json.RawMessage
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	env["created_at"], _ = json.Marshal(time.Now().Add(time.Minute).UTC())
	forged, _ := json.Marshal(env)
	opts := workspaceRestoreOptions() // an inline restore: no CapturedAt
	res, err := Restore(ctx, dst, forged, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dst.WorkspaceExposureGet(ctx, "acme", id); err == nil {
		t.Fatalf("an inline snapshot restored a surface of an owner deleted here (warnings %v)", res.Warnings)
	}
	found := false
	for _, w := range res.Warnings {
		if bytes.Contains([]byte(w), []byte("deletion mark")) {
			found = true
		}
	}
	if !found {
		t.Errorf("warnings = %v; want one naming the deletion mark", res.Warnings)
	}
}

// A restore by id carries the capture time this host recorded: a surface
// made after the owner's delete and re-making, captured after that, is
// restored.
func TestSnapshotSurface_RestoreByIDWithARecordedCaptureRestoresASurfaceMadeAfterTheDelete(t *testing.T) {
	ctx := context.Background()
	dst := deletedAndRemade(t)
	src, id := parkedSource(t)
	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	opts := workspaceRestoreOptions()
	opts.CapturedAt = time.Now().UTC()
	res, err := Restore(ctx, dst, raw, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dst.WorkspaceExposureGet(ctx, "acme", id); err != nil {
		t.Fatalf("a surface made after the delete was not restored: %v (warnings %v)", err, res.Warnings)
	}
}
