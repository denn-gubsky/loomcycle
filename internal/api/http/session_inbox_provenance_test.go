package http

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HS follow-up: a chat's inbox outlives its run (RFC HE F2), so the
// provenance of a file in it is keyed by the session, not the run tree. A
// person's upload into one run of the chat keeps its provenance in the next.

// putIntoChat starts a chat of alice in acme, puts a file into its first
// run's inbox as alice and ends that run the way an idle end does. It returns
// the session and the put's result.
func putIntoChat(t *testing.T, f *volumeFileFixture) (string, string, string) {
	t.Helper()
	run1, sid := f.chatRun(t, "acme", "alice", "", true)
	f.liveChat(t, run1, "acme", sid)
	res, err := f.put(t, twinOwner, run1, "passport.pdf", "application/pdf", chatPDF, int64(len(chatPDF)))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	f.endRun(t, run1)
	return sid, run1, res.Ref
}

func TestSessionInboxProvenance_AnUploadInOneRunOfAChatIsTheUploadersInTheNext(t *testing.T) {
	f := newVolumeFileFixture(t)
	sid, run1, ref := putIntoChat(t, f)

	// The ended run's chat inbox, read with no live tree behind it.
	out, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": run1, "op": "stat", "path": ref})
	if isErr {
		t.Fatal(text)
	}
	if p, _ := out["provenance"].(map[string]any); p["source"] != "client" || p["uploaded_by"] != "alice" {
		t.Fatalf("stat by the ended run = %v, want alice's upload", out["provenance"])
	}

	// The run that continues the chat.
	run2, _ := f.chatRun(t, "acme", "alice", sid, true)
	f.liveChat(t, run2, "acme", sid)
	out, text, isErr = f.call(t, twinOwner, map[string]any{"run_id": run2, "op": "stat", "path": ref})
	if isErr {
		t.Fatal(text)
	}
	if p, _ := out["provenance"].(map[string]any); p["source"] != "client" || p["uploaded_by"] != "alice" {
		t.Fatalf("stat by the next run = %v, want alice's upload", out["provenance"])
	}

	// Kept by the tenant's operator: the writer is bob, so alice reads the
	// kept file only as its uploader.
	if _, text, isErr := f.call(t, twinOperator, map[string]any{"run_id": run2, "op": "keep", "from": ref, "to": "volume:docs:passport.pdf"}); isErr {
		t.Fatalf("keep: %s", text)
	}
	kept, err := f.st.FileProvenanceGet(context.Background(), "acme", "docs", "passport.pdf")
	if err != nil || kept.Source != store.FileProvenanceSourceClient || kept.UploadedBy != "alice" || kept.WrittenBy != "bob" {
		t.Fatalf("kept row = %+v, %v; want alice's upload written by bob", kept, err)
	}
	resp := f.do(t, "GET", volURL("docs", "passport.pdf"), fileTokOwner, "", nil)
	if resp.Code != http.StatusOK || resp.Body.String() != string(chatPDF) || resp.Header().Get("X-Loomcycle-Origin") != "client" {
		t.Fatalf("the uploader's GET = %d %q (origin %q)", resp.Code, resp.Body.String(), resp.Header().Get("X-Loomcycle-Origin"))
	}
}

func TestSessionInboxProvenance_RowsOutliveTheRunAndGoWithTheChatsInbox(t *testing.T) {
	f := newVolumeFileFixture(t)
	sid, _, ref := putIntoChat(t, f)
	ctx := context.Background()
	vol := store.FileProvenanceSessionInboxVolume(sid)
	rel := strings.TrimPrefix(ref, "volume:inbox:")
	if _, err := f.st.FileProvenanceGet(ctx, "acme", vol, rel); err != nil {
		t.Fatalf("the chat's row after its run ended: %v", err)
	}
	if !f.srv.removeSessionInbox(sid, "test") {
		t.Fatal("the chat's inbox was not removed")
	}
	_, err := f.st.FileProvenanceGet(ctx, "acme", vol, rel)
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Fatalf("after the chat's inbox went: err = %v, want the row gone", err)
	}
}
