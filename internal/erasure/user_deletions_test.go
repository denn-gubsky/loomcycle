package erasure_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH §6.13.5: a user's deletion marks are kept on purpose, so a user
// made again under the subject never revives the old one's pages. An
// erasure reports them as retained, with their count, in a dry run too.
func TestService_DeletionMarksAreReportedRetained(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	if err := s.Store.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Store.UserDelete(ctx, "acme", "alice"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for _, dry := range []bool{true, false} {
		req := erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: dry}
		if !dry {
			req.Confirm = "alice"
		}
		res, err := s.Execute(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if r := res.Retained["user_deletions"]; !strings.Contains(r, "1 ") {
			t.Errorf("dry run %v: user_deletions retained = %q; want the mark counted", dry, r)
		}
	}
}
