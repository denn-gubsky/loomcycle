package snapshot

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A surface cannot have come to be after the snapshot that holds it: its
// created_at and persisted_at are held to the capture time, so a forged
// time between a deletion mark the target wrote after the capture and the
// restore does not bring back a deleted owner's surface.
func TestSnapshotSurface_TimesHeldToTheCaptureTime(t *testing.T) {
	ctx := context.Background()
	dst, row := forgedTarget(t)
	captured := time.Now().Add(-time.Hour).UTC()
	if err := dst.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: captured}); err != nil {
		t.Fatal(err)
	}
	if ok, err := dst.UserDelete(ctx, "acme", "alice"); err != nil || !ok {
		t.Fatalf("delete alice = %v, %v", ok, err)
	}
	sec := forgedEntry()
	forged := time.Now().UTC() // after the mark, before the restore
	sec.CreatedAt = forged
	rec, _ := json.Marshal(store.WorkspaceSurfacePersist{Agent: "planner", OnEvent: store.SurfaceOnEventQueue, PersistedAt: forged})
	sec.Persist = string(rec)
	var res RestoreResult
	restoreParkedSurface(ctx, dst, row, sec, RestoreOptions{CapturedAt: captured}, "ws", &res)
	if _, err := dst.WorkspaceExposureGet(ctx, "acme", forgedID); err == nil {
		t.Fatalf("a surface dated after its own snapshot was restored over its owner's later delete (warnings %v)", res.Warnings)
	}
}

// Restored data is held to this host's workspace.surface.max_data_bytes,
// not only to the largest bound a host may set.
func TestSnapshotSurface_DataHeldToTheHostBound(t *testing.T) {
	ctx := context.Background()
	dst, row := forgedTarget(t)
	sec := forgedEntry()
	data := `{"rev":1,"values":{"note":"` + strings.Repeat("x", 4096) + `"}}`
	sec.Data = &data
	var res RestoreResult
	bounds := pageBounds()
	bounds.MaxDataBytes = 1024
	restoreParkedSurface(ctx, dst, row, sec, RestoreOptions{SurfacePages: bounds}, "ws", &res)
	e, err := dst.WorkspaceExposureGet(ctx, "acme", forgedID)
	if err != nil {
		t.Fatalf("not restored: %v (warnings %v)", err, res.Warnings)
	}
	if e.FluidData != nil {
		t.Fatalf("data of %d bytes restored past this host's 1024-byte bound", len(*e.FluidData))
	}
}
