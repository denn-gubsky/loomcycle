package erasure_test

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH §6.13.5: an erasure closes the subject's pages once the account's
// tombstone and deletion mark are written, whether or not the subject has a
// durable workspace; a dry run closes nothing.
func TestService_ErasureClosesTheSubjectsPagesAfterTheTombstone(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	if err := s.Store.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var asked []string
	marked := false
	s.CloseUserPages = func(ctx context.Context, tenant, subject string) error {
		asked = append(asked, tenant+"/"+subject)
		_, marked, _ = s.Store.UserLastDeletedAt(ctx, tenant, subject)
		return nil
	}
	if _, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 0 {
		t.Fatalf("a dry run closed pages: %v", asked)
	}
	if _, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"}); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0] != "acme/alice" {
		t.Fatalf("pages closed for %v; want acme/alice once", asked)
	}
	if !marked {
		t.Fatal("the pages were closed before the erasure's deletion mark was written")
	}
}
