package erasure_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IR §4.2: an erasure removes the pictures the subject's surfaces
// pinned that no other user's surface shows; one another user's surface
// still shows is kept and named in Retained. A picture nobody refers to (say
// another user's, in its grace after their surface closed) is not the
// subject's: it is neither counted nor removed. The report and a dry run
// count them and remove nothing.
func TestService_ErasesTheSurfaceMediaOnlyTheSubjectsSurfacesShow(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	for _, w := range []store.WorkspaceRow{
		{ID: "ws_a", TenantID: "acme", UserID: "alice", Name: "a", WorkerID: "tenant:acme/w1", OwnerRunID: "run-1"},
		{ID: "ws_b", TenantID: "acme", UserID: "bob", Name: "b", WorkerID: "tenant:acme/w1", OwnerRunID: "run-2"},
	} {
		if _, err := s.Store.WorkspaceCreate(ctx, w); err != nil {
			t.Fatal(err)
		}
		e := store.WorkspaceExposure{ID: "xp_" + w.UserID, TenantID: "acme", UserID: w.UserID, WorkspaceID: w.ID, Port: 8790,
			Title: "t", Kind: store.WorkspaceExposurePage}
		if _, err := s.Store.WorkspaceExposureCreate(ctx, e, 4); err != nil {
			t.Fatal(err)
		}
	}
	put := func(text string) string {
		b := []byte(text)
		sum := sha256.Sum256(b)
		m := store.SurfaceMedia{TenantID: "acme", SHA256: hex.EncodeToString(sum[:]), MediaType: "image/png", Size: int64(len(b)), Data: b}
		if _, err := s.Store.SurfaceMediaPut(ctx, m, 1<<20); err != nil {
			t.Fatal(err)
		}
		return m.SHA256
	}
	hers, shared, graced := put("alice's own picture"), put("a picture both show"), put("bob's picture in its grace")
	if err := s.Store.SurfaceMediaSetRefs(ctx, "acme", "xp_alice", []string{hers, shared}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SurfaceMediaSetRefs(ctx, "acme", "xp_bob", []string{shared}); err != nil {
		t.Fatal(err)
	}
	s.CloseUserPages = func(ctx context.Context, tenant, subject string) error {
		_, err := s.Store.WorkspaceExposureClose(ctx, tenant, "xp_"+subject, store.WorkspaceExposureClosedReleased, time.Now())
		return err
	}
	held := func(sha string) bool { _, err := s.Store.SurfaceMediaGet(ctx, "acme", sha); return err == nil }

	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.Tier1.Counts["workspace_surface_media"]; got != 1 {
		t.Errorf("report workspace_surface_media = %d, want 1", got)
	}
	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Deleted["workspace_surface_media"] != 1 || !held(hers) {
		t.Errorf("dry run: deleted %d, hers held %v; want 1 and held", dry.Deleted["workspace_surface_media"], held(hers))
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted["workspace_surface_media"] != 1 || held(hers) || !held(shared) || !held(graced) {
		t.Errorf("deleted %d, hers held %v, shared held %v, graced held %v; want 1, false, true, true",
			res.Deleted["workspace_surface_media"], held(hers), held(shared), held(graced))
	}
	if res.Retained["workspace_surface_media"] == "" {
		t.Error("the kept shared picture is not named in Retained")
	}

	// Bob shares nothing with anyone now: his erasure keeps no picture back,
	// so Retained says nothing of one.
	resBob, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "bob", Confirm: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	if resBob.Deleted["workspace_surface_media"] != 1 || held(shared) || !held(graced) {
		t.Errorf("bob: deleted %d, shared held %v, graced held %v; want 1, false, true", resBob.Deleted["workspace_surface_media"], held(shared), held(graced))
	}
	if resBob.Retained["workspace_surface_media"] != "" {
		t.Error("Retained names a kept picture though none was kept")
	}
}
