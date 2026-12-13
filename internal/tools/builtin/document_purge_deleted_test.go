package builtin

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// RFC HW §3.4: the deleted sweep removes a deleted document or chunk subtree for
// good once its window has passed, and never one restored meanwhile.

func deletedAtOf(t *testing.T, d *Document, ctx context.Context, table, id string) int64 {
	t.Helper()
	key, _ := softUserKey(t, d, ctx)
	res, err := d.query(ctx, key, `SELECT deleted_at FROM `+table+` WHERE id = ?`, id)
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("deleted_at of %s %s: %v %v", table, id, res, err)
	}
	at, _ := asInt64(res.Rows[0][0])
	return at
}

// TestPurgeDeleted_RemovesAfterTheWindowAndNotBefore: inside the window nothing
// goes; past it the document's rows and bodies go, and a deleted chunk subtree
// of a live document goes with its rows.
func TestPurgeDeleted_RemovesAfterTheWindowAndNotBefore(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Old Doc", "/hw/old")
		c := histCreateChunk(t, d, ctx, doc, "", "Old Section", "old body")
		live := histCreateDocument(t, d, ctx, "Live Doc", "/hw/live-purge")
		top := histCreateChunk(t, d, ctx, live, "", "Top", "t")
		below := histCreateChunk(t, d, ctx, live, top, "Below", "b")
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, doc))
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, top))
		key, mscope := softUserKey(t, d, ctx)

		before := time.Now().Add(-time.Hour).UnixNano() // deleted after this: still in the window
		if n, err := d.PurgeDeleted(context.Background(), key, mscope, before, 100); err != nil || n != 0 {
			t.Fatalf("inside the window: removed %d (err %v), want 0", n, err)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM documents WHERE id = ?`, doc); n != 1 {
			t.Fatalf("a document inside its window was removed")
		}

		after := time.Now().Add(time.Minute).UnixNano()
		if n, err := d.PurgeDeleted(context.Background(), key, mscope, after, 100); err != nil || n != 2 {
			t.Fatalf("past the window: removed %d (err %v), want the document and the subtree", n, err)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM documents WHERE id = ?`, doc); n != 0 {
			t.Errorf("the document row is still there")
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM chunks WHERE id IN (?, ?, ?)`, c, top, below); n != 0 {
			t.Errorf("%d deleted chunk rows are still there", n)
		}
		if softBodyHeld(t, d, ctx, c) || softBodyHeld(t, d, ctx, top) || softBodyHeld(t, d, ctx, below) {
			t.Errorf("a removed chunk's body is still in Memory")
		}
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, live))
	})
}

// TestPurgeDeleted_LeavesADocumentRestoredDuringThePass: the sweep lists a
// candidate, a restore lands, then the sweep reaches it: the re-read inside the
// deleting transaction sees the restore and leaves the document. Deleted again
// since, it carries another deleted_at and is left too, to its own window.
func TestPurgeDeleted_LeavesADocumentRestoredDuringThePass(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Racing Doc", "/hw/racing")
		c := histCreateChunk(t, d, ctx, doc, "", "Racing Section", "racing body")
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, doc))
		listed := deletedAtOf(t, d, ctx, "documents", doc) // what the sweep's listing read
		key, mscope := softUserKey(t, d, ctx)

		mustDoc(t, d, restoreOperator(ctx), fmt.Sprintf(`{"op":"restore_document","scope":"user","id":%q}`, doc))
		pctx := purgeCtx(context.Background(), key)
		if removed, err := d.purgeDocument(pctx, key, mscope, doc, listed); err != nil || removed {
			t.Fatalf("purge of a document restored during the pass: removed=%v err=%v", removed, err)
		}
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, doc))
		if !softBodyHeld(t, d, ctx, c) {
			t.Errorf("the restored document lost its body to the sweep")
		}

		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, doc))
		if removed, err := d.purgeDocument(pctx, key, mscope, doc, listed); err != nil || removed {
			t.Fatalf("purge with the first delete's time of a document deleted again: removed=%v err=%v", removed, err)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM documents WHERE id = ?`, doc); n != 1 {
			t.Errorf("the second delete's rows were removed before their own window")
		}
	})
}
