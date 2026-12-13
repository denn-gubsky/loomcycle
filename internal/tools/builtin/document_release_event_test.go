package builtin

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IB §3.3: the documents/released event.

// releasedEvents is every documents/released payload the recorder holds.
func releasedEvents(t *testing.T, w *recordingWriter) []map[string]any {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []map[string]any
	for _, m := range w.msgs {
		if m.Channel != "documents/released" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal(m.Payload, &ev); err != nil {
			t.Fatal(err)
		}
		ev["_scope"] = string(m.Scope)
		out = append(out, ev)
	}
	return out
}

// TestDocumentRelease_TakePublishesReleasedOnceComplete (RFC IB §3.3): a complete take
// publishes {release_id, name, root_path, scope, actor} on documents/released at its
// scope; a refused take and one cut off before it completed publish nothing.
func TestDocumentRelease_TakePublishesReleasedOnceComplete(t *testing.T) {
	d, base, _ := documentFixture(t)
	w := withRecorder(d)
	ctx := releaseGranted(base)
	seedCopyDocs(t, d, ctx)
	rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"approved"}`)
	evs := releasedEvents(t, w)
	if len(evs) != 1 {
		t.Fatalf("events = %v, want one", evs)
	}
	want := map[string]any{"release_id": rel.ID, "name": "approved", "root_path": "/proj", "scope": "user",
		"actor": tools.RunIdentity(ctx).UserID, "_scope": "user"}
	if fmt.Sprint(evs[0]) != fmt.Sprint(want) {
		t.Errorf("event = %v, want %v", evs[0], want)
	}

	if _, r := docExec(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"approved"}`); !r.IsError {
		t.Fatal("a duplicate name was taken")
	}
	d.afterReleaseBatch = func() error { return fmt.Errorf("cut off") }
	if _, r := docExec(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"cut"}`); !r.IsError {
		t.Fatal("a take cut off mid-write reported success")
	}
	if evs := releasedEvents(t, w); len(evs) != 1 {
		t.Errorf("a refused or incomplete take published: %v", evs)
	}
}

// TestDocumentRelease_ReleasedIsWithheldWhenTheCallerSeesPartOfTheScope: as for
// documents/ingested, a caller whose rules hide part of the scope publishes nothing,
// and the answer says why.
func TestDocumentRelease_ReleasedIsWithheldWhenTheCallerSeesPartOfTheScope(t *testing.T) {
	d, base, _ := documentFixture(t)
	w := withRecorder(d)
	seedACLDocs(t, d, tenantDocCtx(base, nil))
	deny := aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"document:tenant:/kb/secret/**"}})
	ctx := releaseGranted(tenantDocCtx(base, deny))
	out := copyExec(t, d, ctx, `{"op":"take_release","scope":"tenant","under_path":"/kb/public","name":"public"}`)
	if evs := releasedEvents(t, w); len(evs) != 0 {
		t.Errorf("published although part of the scope is hidden: %v", evs)
	}
	if why, _ := out["not_announced"].(string); !strings.Contains(why, "documents/released") {
		t.Errorf("not_announced = %v", out["not_announced"])
	}
}
