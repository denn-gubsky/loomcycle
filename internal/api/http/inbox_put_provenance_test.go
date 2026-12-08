package http

import (
	"context"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HE F4 / RFC HS S1: a put records the person's upload, bound to its
// bytes; a keep of it into a dynamic volume carries it and names the run's
// user as the writer; the tree's purge drops the inbox's rows.

func TestInboxPut_RecordsTheUploadsProvenanceFromThePrincipal(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.liveRun(t, "acme", "alice")
	data := []byte("%PDF-1.7\nthe passport")
	res, err := f.put(t, twinOwner, runID, "passport.pdf", "application/pdf", data, int64(len(data)))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	row, err := f.st.FileProvenanceGet(context.Background(), "acme", store.FileProvenanceInboxVolume(runID), "documents/passport.pdf")
	if err != nil {
		t.Fatalf("no provenance row: %v", err)
	}
	if row.Source != store.FileProvenanceSourceClient || row.UploadedBy != "alice" || row.UploadedAt == nil ||
		row.SHA256 != res.SHA256 || row.RunID != runID || row.WrittenBy != "" {
		t.Fatalf("row = %+v", row)
	}
	out, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "stat", "path": res.Ref})
	if isErr {
		t.Fatal(text)
	}
	p, _ := out["provenance"].(map[string]any)
	if p["source"] != "client" || p["uploaded_by"] != "alice" || p["sha256"] != res.SHA256 {
		t.Fatalf("stat provenance = %v", out["provenance"])
	}

	// Kept into a dynamic volume: carried, the writer the run's user.
	f.mkVolume(t, "acme", "docs", "rw")
	if _, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "keep", "from": res.Ref, "to": "volume:docs:passport.pdf"}); isErr {
		t.Fatalf("keep: %s", text)
	}
	// (The off-run twin's stat reads the inbox only; the kept row is read
	// from the store.) The twin writes as its caller, off the run: the
	// writer is the caller's subject, with no writing run; the run the
	// upload arrived in is carried.
	kept, err := f.st.FileProvenanceGet(context.Background(), "acme", "docs", "passport.pdf")
	if err != nil || kept.Source != "client" || kept.UploadedBy != "alice" || kept.WrittenBy != "alice" ||
		kept.WrittenByRun != "" || kept.RunID != runID || kept.SHA256 != res.SHA256 {
		t.Fatalf("kept row = %+v, %v", kept, err)
	}
}

func TestInboxPut_TreePurgeDropsTheInboxProvenance(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.liveRun(t, "acme", "alice")
	data := []byte("%PDF-1.7\nx")
	if _, err := f.put(t, twinOwner, runID, "x.pdf", "application/pdf", data, int64(len(data))); err != nil {
		t.Fatalf("put: %v", err)
	}
	f.srv.purgeEphemeralVolumesForRun(runID)
	_, err := f.st.FileProvenanceGet(context.Background(), "acme", store.FileProvenanceInboxVolume(runID), "documents/x.pdf")
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Fatalf("after the purge: err = %v, want the row gone", err)
	}
}
