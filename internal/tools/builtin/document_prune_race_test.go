package builtin

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// writeBeforePruneDelete runs write once, the first time the prune asks whether change
// capture is on: after it has selected the chunks to prune, before it deletes the
// first one.
type writeBeforePruneDelete struct {
	store.Store
	write func()
	armed bool
}

func (w *writeBeforePruneDelete) CapturesChanges() bool {
	if w.armed {
		w.armed = false
		w.write()
	}
	return false
}

// TestPruneRetiredChunks_AChunkThatStopsBeingEligibleMidPassIsKept: the prune selects
// the retired chunks, then deletes each one. A chunk rewritten in between — here made
// evidential, which the prune exempts — must be re-read before it is deleted, or the
// prune removes a chunk and its body that are no longer its to remove (code review
// 2026-11-29, F-1 follow-up: a deleting sweeper re-reads the row before it deletes).
func TestPruneRetiredChunks_AChunkThatStopsBeingEligibleMidPassIsKept(t *testing.T) {
	d, ctx, ids := pruneFixture(t)
	key, mscope, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	w := &writeBeforePruneDelete{Store: d.Store}
	w.write = func() {
		if _, r := docExec(t, d, ctx, `{"op":"upsert_chunk","scope":"user","natural_key":"k:retired","document_id":"`+
			d.chunkDocumentID(ctx, key, ids["retired"])+`","class":"evidential","body":"now the evidence"}`); r.IsError {
			t.Errorf("reclassify mid-pass: %s", r.Text)
		}
	}
	d.Store = w
	w.armed = true

	n, err := d.PruneRetiredChunks(context.Background(), key, mscope, 1<<62, false)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if w.armed {
		t.Fatal("the mid-pass write never ran")
	}
	if n != 0 {
		t.Errorf("pruned %d chunks, want 0: the only candidate became evidential before its delete", n)
	}
	if _, r := docExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+ids["retired"]+`"}`); r.IsError {
		t.Errorf("the chunk made evidential mid-pass was pruned: %s", r.Text)
	}
	if !bodyExists(t, d, ctx, mscope, key, ids["retired"]) {
		t.Error("the chunk made evidential mid-pass lost its body")
	}
}
