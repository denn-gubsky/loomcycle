package inbox_test

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox/inboxtest"
)

// A chat's inbox outlives its run, so its provenance rows are keyed by the
// session: every run of the chat reads the same key. A tree's own inbox, and
// a context with no inbox, keep the run tree's key.
func TestProvenanceVolume_AChatsInboxIsKeyedBySessionAndATreesByItsRoot(t *testing.T) {
	svc := inbox.Service{DynamicRoot: t.TempDir()}
	for _, run := range []string{"run-1", "run-2"} {
		chat := inboxtest.NewSession(t, run, "sess-1", false, svc)
		if got, want := inbox.ProvenanceVolume(chat.Ctx, run), store.FileProvenanceSessionInboxVolume("sess-1"); got != want {
			t.Errorf("chat run %s: key %q, want %q", run, got, want)
		}
	}
	tree := inboxtest.New(t, "root-1", svc)
	if got, want := inbox.ProvenanceVolume(tree.Ctx, "root-1"), store.FileProvenanceInboxVolume("root-1"); got != want {
		t.Errorf("tree: key %q, want %q", got, want)
	}
	if got, want := inbox.ProvenanceVolume(context.Background(), "root-1"), store.FileProvenanceInboxVolume("root-1"); got != want {
		t.Errorf("no inbox: key %q, want %q", got, want)
	}
}
