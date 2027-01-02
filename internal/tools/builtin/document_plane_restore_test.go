package builtin

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// An operator loses documents and restores yesterday's snapshot into the live
// system. The documents table is not empty, so the scope cannot be restored:
// the restore says so, names the tables, and brings no tag back without its
// document. Into an empty scope the same snapshot restores whole, and again.
func TestDocumentPlane_ASnapshotRestoreIntoALiveScopeIsReportedNotCounted(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		kept := histCreateDocument(t, d, ctx, "Kept", "/f13/kept")
		lost := histCreateDocument(t, d, ctx, "Lost", "/f13/lost")
		c := histCreateChunk(t, d, ctx, lost, "", "Section", "the lost body")
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"add_tags","scope":"user","id":%q,"tags":["f13"]}`, c)); r.IsError {
			t.Fatalf("add_tags: %s", r.Text)
		}
		_, raw, err := snapshot.Capture(context.Background(), d.Store, snapshot.CaptureOptions{SqlMem: d.SqlMem})
		if err != nil {
			t.Fatal(err)
		}
		key, _ := softUserKey(t, d, ctx)
		for _, stmt := range []string{
			`DELETE FROM chunk_tags WHERE chunk_id IN (SELECT id FROM chunks WHERE document_id = ?)`,
			`DELETE FROM chunks WHERE document_id = ?`, `DELETE FROM documents WHERE id = ?`,
		} {
			if err := d.exec(ctx, key, stmt, lost); err != nil {
				t.Fatal(err)
			}
		}

		res, err := snapshot.Restore(context.Background(), d.Store, raw, snapshot.RestoreOptions{SqlMem: d.SqlMem})
		if err != nil {
			t.Fatal(err)
		}
		if res.SqlMemScopesRestored != 0 || res.SqlMemScopesSkipped != 1 || len(res.SqlMemSkipped) != 1 {
			t.Fatalf("restored %d, skipped %d (%+v); want the scope skipped", res.SqlMemScopesRestored, res.SqlMemScopesSkipped, res.SqlMemSkipped)
		}
		var tables []string
		for _, tb := range res.SqlMemSkipped[0].Tables {
			tables = append(tables, tb.Name)
		}
		if !slices.Contains(tables, "documents") || !slices.Contains(tables, "chunks") || slices.Contains(tables, "chunk_tags") {
			t.Errorf("tables in the way = %v; want documents and chunks, not the empty chunk_tags", tables)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM chunk_tags`); n != 0 {
			t.Errorf("%d tags came back without their document", n)
		}
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, kept)); r.IsError {
			t.Errorf("the live document: %s", r.Text)
		}

		// The way back: the same snapshot into an empty scope.
		if _, err := d.SqlMem.DropScope(context.Background(), key); err != nil {
			t.Fatal(err)
		}
		st, err := teststore.Open(t, ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		d.Store = st
		for i := 0; i < 2; i++ {
			res, err := snapshot.Restore(context.Background(), st, raw, snapshot.RestoreOptions{SqlMem: d.SqlMem})
			if err != nil {
				t.Fatal(err)
			}
			if res.SqlMemScopesRestored != 1 || res.SqlMemScopesSkipped != 0 || res.SqlMemSkipped != nil {
				t.Fatalf("restore %d into an empty scope: %+v", i, res)
			}
			// By id: this restore wires no validator, so it brings no path names back.
			if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, lost)); r.IsError {
				t.Fatalf("restore %d: the lost document: %s", i, r.Text)
			}
			if n := softCount(t, d, ctx, `SELECT count(*) FROM chunk_tags WHERE chunk_id = ?`, c); n != 1 {
				t.Errorf("restore %d: %d tags on the lost section, want 1", i, n)
			}
		}
	})
}
