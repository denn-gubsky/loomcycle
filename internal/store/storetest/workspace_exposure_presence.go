package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH P3 (§6.8): a surface's presence notices are the owning agent's
// opt-in, kept on its live row in its own tenant, and read back with it.
func testWorkspaceExposurePresenceEventsOnTheLiveRow(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	if e := exposureRow(t, s, "acme", "ex1"); e.PresenceEvents {
		t.Fatal("a new surface tells presence")
	}
	if ok, err := s.WorkspaceExposureSetPresenceEvents(ctx, "other", "ex1", true); err != nil || ok {
		t.Fatalf("another tenant's write = %v, %v; want none", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.PresenceEvents {
		t.Fatal("another tenant turned presence on")
	}
	if ok, err := s.WorkspaceExposureSetPresenceEvents(ctx, "acme", "ex1", true); err != nil || !ok {
		t.Fatalf("on = %v, %v", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); !e.PresenceEvents {
		t.Fatal("presence on did not read back")
	}
	if ok, err := s.WorkspaceExposureSetPresenceEvents(ctx, "acme", "ex1", false); err != nil || !ok {
		t.Fatalf("off = %v, %v", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.PresenceEvents {
		t.Fatal("presence off did not read back")
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", "closed", time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetPresenceEvents(ctx, "acme", "ex1", true); err != nil || ok {
		t.Fatalf("a closed row's write = %v, %v; want none", ok, err)
	}
}
