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

// RFC IH: an erasure removes the subject's traces on other people's shared
// surfaces: their presence rows and the member entries naming them, no one
// else's. A dry run counts them and removes nothing; the report counts them.
func TestService_ErasesTheSubjectsPresenceAndMemberEntries(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	if _, err := s.Store.WorkspaceCreate(ctx, store.WorkspaceRow{ID: "ws_b", TenantID: "acme", UserID: "bob", Name: "board",
		WorkerID: "tenant:acme/w1", Engine: "host", OwnerRunID: "run-b", OwnerAgentID: "ag_b", RootRunID: "run-b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.WorkspaceExposureCreate(ctx, store.WorkspaceExposure{ID: "ex_b", TenantID: "acme", UserID: "bob",
		WorkspaceID: "ws_b", Port: 8000, Title: "t", Kind: store.WorkspaceExposurePage}, 4); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := s.Store.WorkspaceExposureMemberPut(ctx, "acme", "ex_b", []store.WorkspaceExposureMember{
		{TenantID: "acme", ExposureID: "ex_b", Kind: store.WorkspaceMemberUser, MemberID: "alice", Role: "participant", CreatedAt: now},
		{TenantID: "acme", ExposureID: "ex_b", Kind: store.WorkspaceMemberUser, MemberID: "carol", Role: "viewer", CreatedAt: now},
	}, false, 10, false); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"alice", "carol"} {
		if err := s.Store.WorkspaceExposurePresenceNote(ctx, "acme", "ex_b", who, "page1", "participant", now, now.Add(-time.Minute), now.Add(-24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if p, m := rep.Tier1.Counts["workspace_surface_presence"], rep.Tier1.Counts["workspace_surface_members"]; p != 1 || m != 1 {
		t.Fatalf("report counts presence %d, members %d; want 1 and 1", p, m)
	}
	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Deleted["workspace_surface_presence"] != 1 || dry.Deleted["workspace_surface_members"] != 1 {
		t.Fatalf("dry run deleted %v; want 1 presence row and 1 entry", dry.Deleted)
	}
	if ms, _ := s.Store.WorkspaceExposureMemberList(ctx, "acme", "ex_b"); len(ms) != 2 {
		t.Fatalf("a dry run removed entries: %+v", ms)
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted["workspace_surface_presence"] != 1 || res.Deleted["workspace_surface_members"] != 1 {
		t.Fatalf("erasure deleted %v; want 1 presence row and 1 entry", res.Deleted)
	}
	if ms, _ := s.Store.WorkspaceExposureMemberList(ctx, "acme", "ex_b"); len(ms) != 1 || ms[0].MemberID != "carol" {
		t.Fatalf("entries after the erasure: %+v; want carol's only", ms)
	}
	ps, _ := s.Store.WorkspaceExposurePresenceList(ctx, "acme", "ex_b", time.Time{})
	if len(ps) != 1 || ps[0].Subject != "carol" {
		t.Fatalf("presence after the erasure: %+v; want carol's only", ps)
	}
	// What still names alice on bob's surface is named, not left out.
	for _, plane := range []string{"workspace_surface_claims", "workspace_surface_messages", "workspace_surface_member_audit"} {
		if res.Retained[plane] == "" {
			t.Errorf("retained has no %s; want it named with its reason", plane)
		}
	}
}
