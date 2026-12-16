package http

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
)

// fakeErasedSurfaces records which close of a user's pages ran, and with
// which reason: the erasure's (erased) or the user delete's (owner_gone).
type fakeErasedSurfaces struct {
	workspaceExposures
	reasons []string
}

func (c *fakeErasedSurfaces) CloseUserSurfaces(_ context.Context, tenantID, subject string) error {
	c.reasons = append(c.reasons, tenantID+"/"+subject+" owner_gone")
	return nil
}

func (c *fakeErasedSurfaces) CloseErasedUserSurfaces(_ context.Context, tenantID, subject string) error {
	c.reasons = append(c.reasons, tenantID+"/"+subject+" erased")
	return nil
}

// The server's erasure service closes the subject's pages through the
// erasure's own close (reason erased), never the user delete's (owner_gone):
// reverting the wiring in erasureService fails this.
func TestErasureService_ClosesTheSubjectsPagesErased(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedUser(t, st, "acme", "alice", "tenant", "active")
	c := &fakeErasedSurfaces{}
	s.SetWorkspaceExposures(c, config.WorkspaceExposeConfig{}, 0)
	if _, err := s.erasureService().Execute(context.Background(), erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"}); err != nil {
		t.Fatal(err)
	}
	if len(c.reasons) != 1 || c.reasons[0] != "acme/alice erased" {
		t.Fatalf("closes = %v; want acme/alice's pages closed once, reason erased", c.reasons)
	}
}
