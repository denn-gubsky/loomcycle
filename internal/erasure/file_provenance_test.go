package erasure_test

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HE F4 / RFC HS S1: file provenance names a user as uploader and as
// writer. A subject's erasure reports the rows naming it, changes nothing on
// a dry run, and clears its name from both columns in its own tenant; the
// rows, and every other user's name, stay.
func TestService_ClearsTheSubjectFromFileProvenance(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	at := time.Now().UTC()
	rows := []store.FileProvenanceRow{
		{TenantID: "acme", Volume: "docs", Path: "uploaded.pdf", SHA256: "a", Source: store.FileProvenanceSourceClient, UploadedBy: "alice", UploadedAt: &at, WrittenBy: "bob"},
		{TenantID: "acme", Volume: "docs", Path: "written.pdf", SHA256: "b", Source: store.FileProvenanceSourceRun, WrittenBy: "alice", WrittenByRun: "run-1"},
		{TenantID: "acme", Volume: "docs", Path: "bobs.pdf", SHA256: "c", Source: store.FileProvenanceSourceRun, WrittenBy: "bob"},
		{TenantID: "globex", Volume: "docs", Path: "written.pdf", SHA256: "d", Source: store.FileProvenanceSourceRun, WrittenBy: "alice"},
	}
	for _, r := range rows {
		if err := s.Store.FileProvenancePut(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.Tier1.Counts["file_provenance_names"]; got != 2 {
		t.Errorf("report file_provenance_names = %d, want 2 (errors %v)", got, rep.Errors)
	}
	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Deleted["file_provenance_names"] != 2 {
		t.Errorf("dry run counts %d, want 2", dry.Deleted["file_provenance_names"])
	}
	if r, _ := s.Store.FileProvenanceGet(ctx, "acme", "docs", "written.pdf"); r.WrittenBy != "alice" {
		t.Fatalf("a dry run cleared the name: %+v", r)
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted["file_provenance_names"] != 2 {
		t.Errorf("erasure cleared %d rows, want 2 (errors %v)", res.Deleted["file_provenance_names"], res.Errors)
	}
	for path, want := range map[string][2]string{
		"uploaded.pdf": {"", "bob"},
		"written.pdf":  {"", ""},
		"bobs.pdf":     {"", "bob"},
	} {
		r, err := s.Store.FileProvenanceGet(ctx, "acme", "docs", path)
		if err != nil || r.UploadedBy != want[0] || r.WrittenBy != want[1] {
			t.Errorf("%s: %+v, %v; want uploaded_by %q written_by %q", path, r, err, want[0], want[1])
		}
	}
	if r, _ := s.Store.FileProvenanceGet(ctx, "globex", "docs", "written.pdf"); r.WrittenBy != "alice" {
		t.Errorf("another tenant's row was cleared: %+v", r)
	}
}
