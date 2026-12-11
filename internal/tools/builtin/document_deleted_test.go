package builtin

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// RFC HW P1a: nothing sets deleted_at yet, so these tests mark rows directly in the
// database, the way P1b's delete will, and check that the read ops hide them. Every
// case runs on sqlite and (with LOOMCYCLE_TEST_SQLMEM_PG_DSN) postgres.

func deletedBothTiers(t *testing.T, fn func(*testing.T, *Document, context.Context)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		d, ctx, _ := documentFixture(t)
		fn(t, d, ctx)
	})
	t.Run("postgres", func(t *testing.T) {
		d, ctx := pgDocumentOrSkip(t)
		fn(t, d, ctx)
	})
}

// markDeleted sets deleted_at on a document and its chunks (docID != ""), or on one
// chunk (chunkID != ""), in the user scope.
func markDeleted(t *testing.T, d *Document, ctx context.Context, docID, chunkID string) {
	t.Helper()
	key, _, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatalf("resolveScope: %v", err)
	}
	now := time.Now().UnixNano()
	if docID != "" {
		if err := d.exec(ctx, key, `UPDATE documents SET deleted_at = ?, deleted_by = 'test' WHERE id = ?`, now, docID); err != nil {
			t.Fatalf("mark document: %v", err)
		}
		if err := d.exec(ctx, key, `UPDATE chunks SET deleted_at = ?, deleted_by = 'test' WHERE document_id = ?`, now, docID); err != nil {
			t.Fatalf("mark document chunks: %v", err)
		}
	}
	if chunkID != "" {
		if err := d.exec(ctx, key, `UPDATE chunks SET deleted_at = ?, deleted_by = 'test' WHERE id = ?`, now, chunkID); err != nil {
			t.Fatalf("mark chunk: %v", err)
		}
	}
}

func deletedIDsOf(out map[string]any, field, idKey string) map[string]bool {
	ids := map[string]bool{}
	rows, _ := out[field].([]any)
	for _, r := range rows {
		if m, ok := r.(map[string]any); ok {
			if id, ok := m[idKey].(string); ok {
				ids[id] = true
			}
		}
	}
	return ids
}

// TestDocumentDeleted_MarkedDocumentIsHiddenFromReadsAndWrites: a document whose
// rows carry deleted_at answers not found to the read ops and to a write that
// addresses it, and drops out of the listings; a live document beside it does not.
func TestDocumentDeleted_MarkedDocumentIsHiddenFromReadsAndWrites(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		gone := histCreateDocument(t, d, ctx, "Gone Doc", "/hw/gone")
		goneChunk := histCreateChunk(t, d, ctx, gone, "", "Gone Section", "alpha needle text")
		live := histCreateDocument(t, d, ctx, "Live Doc", "/hw/live")
		liveChunk := histCreateChunk(t, d, ctx, live, "", "Live Section", "beta text")
		markDeleted(t, d, ctx, gone, "")

		for _, op := range []string{
			fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, gone),
			fmt.Sprintf(`{"op":"export_md","scope":"user","id":%q}`, gone),
			fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, goneChunk),
			fmt.Sprintf(`{"op":"lineage","scope":"user","id":%q}`, goneChunk),
			fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":1,"body":"x"}`, goneChunk),
			fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"New","body":"x"}`, gone),
		} {
			if _, r := docExec(t, d, ctx, op); !r.IsError {
				t.Errorf("%s on a deleted document succeeded: %s", op, r.Text)
			}
		}
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, liveChunk)); r.IsError {
			t.Fatalf("get_chunk on the live document: %s", r.Text)
		}

		out, r := docExec(t, d, ctx, `{"op":"query_documents","scope":"user"}`)
		if r.IsError {
			t.Fatalf("query_documents: %s", r.Text)
		}
		docs := deletedIDsOf(out, "documents", "document_id")
		if docs[gone] || !docs[live] {
			t.Errorf("query_documents = %v, want %s and not %s", docs, live, gone)
		}

		out, r = docExec(t, d, ctx, `{"op":"query_chunks","scope":"user"}`)
		if r.IsError {
			t.Fatalf("query_chunks: %s", r.Text)
		}
		chunks := deletedIDsOf(out, "chunks", "id")
		if chunks[goneChunk] || !chunks[liveChunk] {
			t.Errorf("query_chunks = %v, want %s and not %s", chunks, liveChunk, goneChunk)
		}
	})
}

// TestDocumentDeleted_MarkedChunkIsHiddenFromItsLiveDocument: one deleted chunk of
// a live document is absent from the document's reads, the rest stays.
func TestDocumentDeleted_MarkedChunkIsHiddenFromItsLiveDocument(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Half Doc", "/hw/half")
		keep := histCreateChunk(t, d, ctx, doc, "", "Kept Section", "kept body")
		drop := histCreateChunk(t, d, ctx, doc, "", "Dropped Section", "dropped body")
		markDeleted(t, d, ctx, "", drop)

		out, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"export_md","scope":"user","id":%q}`, doc))
		if r.IsError {
			t.Fatalf("export_md: %s", r.Text)
		}
		md, _ := out["markdown"].(string)
		if !strings.Contains(md, "Kept Section") || strings.Contains(md, "Dropped Section") {
			t.Errorf("export_md shows the deleted chunk or lost the kept one:\n%s", md)
		}
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, drop)); !r.IsError {
			t.Errorf("get_chunk on a deleted chunk succeeded: %s", r.Text)
		}
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, keep)); r.IsError {
			t.Errorf("get_chunk on the kept chunk: %s", r.Text)
		}
		_, r = docExec(t, d, ctx, fmt.Sprintf(`{"op":"graph_snapshot","scope":"user","document_ids":[%q]}`, doc))
		if r.IsError || strings.Contains(r.Text, drop) || !strings.Contains(r.Text, keep) {
			t.Errorf("graph_snapshot shows the deleted chunk or lost the kept one: %s", r.Text)
		}
	})
}

// TestDocumentDeleted_RawQueryChunksCannotSeeMarkedRows: query_chunks sql= runs
// under shadow views, so a deleted chunk's row, title and tags are absent from
// whatever the caller's SELECT reads.
func TestDocumentDeleted_RawQueryChunksCannotSeeMarkedRows(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Raw Doc", "/hw/raw")
		keep := histCreateChunk(t, d, ctx, doc, "", "Kept Raw", "kept body")
		drop := histCreateChunk(t, d, ctx, doc, "", "Secret Raw Title", "dropped body")
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"add_tags","scope":"user","id":%q,"tags":["hw-secret"]}`, drop)); r.IsError {
			t.Fatalf("add_tags: %s", r.Text)
		}
		markDeleted(t, d, ctx, "", drop)

		for _, q := range []string{
			`SELECT id, title FROM chunks`,
			`SELECT chunk_id, tag FROM chunk_tags`,
			`SELECT chunk_id, body FROM chunk_revisions`,
		} {
			_, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"query_chunks","scope":"user","sql":%q}`, q))
			if r.IsError {
				t.Fatalf("query_chunks sql=%q: %s", q, r.Text)
			}
			if strings.Contains(r.Text, drop) || strings.Contains(r.Text, "Secret Raw Title") || strings.Contains(r.Text, "hw-secret") || strings.Contains(r.Text, "dropped body") {
				t.Errorf("query_chunks sql=%q shows the deleted chunk: %s", q, r.Text)
			}
		}
		_, r := docExec(t, d, ctx, `{"op":"query_chunks","scope":"user","sql":"SELECT id FROM chunks"}`)
		if r.IsError || !strings.Contains(r.Text, keep) {
			t.Errorf("query_chunks sql lost the live chunk: %s", r.Text)
		}
	})
}

// TestDocumentDeleted_ColumnsAreAddedToAnExistingScope: provisioning adds the
// soft-delete columns to a scope made before them (here, dropped and re-added by
// hand), so the filtered reads keep working after an upgrade.
func TestDocumentDeleted_ColumnsAreAddedToAnExistingScope(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Upgrade Doc", "/hw/upgrade")
		key, _, err := d.resolveScope(ctx, "user")
		if err != nil {
			t.Fatalf("resolveScope: %v", err)
		}
		for _, c := range deletedColumns {
			if !d.tableHasColumn(ctx, key, c.table, c.col) {
				t.Errorf("%s.%s missing after provisioning", c.table, c.col)
			}
		}
		// Re-provisioning is a no-op on a scope that has them.
		if err := d.migrateDeletedColumns(ctx, key); err != nil {
			t.Fatalf("migrateDeletedColumns again: %v", err)
		}
		// Take the scope back to its shape before them, as one provisioned by an
		// older runtime, and let the next op bring it up to date.
		for _, idx := range []string{"documents_deleted_at", "chunks_deleted_at"} {
			if err := d.exec(ctx, key, `DROP INDEX `+idx); err != nil {
				t.Fatalf("drop index %s: %v", idx, err)
			}
		}
		for _, c := range deletedColumns {
			if err := d.exec(ctx, key, `ALTER TABLE `+c.table+` DROP COLUMN `+c.col); err != nil {
				t.Fatalf("drop %s.%s: %v", c.table, c.col, err)
			}
		}
		d.docSQL().ForgetEnsured(key)
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, doc)); r.IsError {
			t.Fatalf("get_document after the upgrade: %s", r.Text)
		}
		for _, c := range deletedColumns {
			if !d.tableHasColumn(ctx, key, c.table, c.col) {
				t.Errorf("%s.%s not added back by provisioning", c.table, c.col)
			}
		}
	})
}
