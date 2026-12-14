package builtin

// document_deleted.go — the columns RFC HW soft delete keeps on the document
// plane, and the raw-SQL shadow that hides deleted rows (RFC HW P1a).
//
// A deleted document or chunk keeps its rows until the retention sweep removes
// them, so a restore can bring it back. P1a adds the columns and makes every read
// skip a row whose deleted_at is set; nothing sets deleted_at yet (P1b does), so
// the filters change no answer today. TestDocumentDeletedCensus_* keeps every
// read of documents and chunks filtered.

import (
	"context"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// deletedColumns are the columns soft delete adds, per table. All nullable, so a
// row written before them reads as live.
//
//   - deleted_at / deleted_by on documents and chunks: when the row was deleted
//     (unix nanos) and by whom (the actor, as chunk_revisions.actor records it).
//   - deleted_paths on documents: the Path names a delete removes, so a restore can
//     put them back (RFC HW Q9; dirents live in the main store and cannot be joined).
//   - deleted_natural_key on chunk_memory_meta, deleted_identity_key and
//     deleted_work_key on chunks: the unique keys a delete moves out of their unique
//     indexes, so a fresh row can take the key and a restore can put it back (RFC HW
//     Q10).
var deletedColumns = []struct{ table, col, typ string }{
	{"documents", "deleted_at", "BIGINT"},
	{"documents", "deleted_by", "TEXT"},
	{"documents", "deleted_paths", "TEXT"},
	{"chunks", "deleted_at", "BIGINT"},
	{"chunks", "deleted_by", "TEXT"},
	{"chunks", "deleted_identity_key", "TEXT"},
	{"chunks", "deleted_work_key", "TEXT"},
	{"chunk_memory_meta", "deleted_natural_key", "TEXT"},
}

// migrateDeletedColumns adds the soft-delete columns to a scope, new or old (a
// CREATE TABLE IF NOT EXISTS leaves an existing table alone, so they come by ALTER
// everywhere), and the indexes the retention sweep reads by.
//
// It runs first among the migrations: the later ones read documents and chunks
// through statements that filter on deleted_at.
func (d *Document) migrateDeletedColumns(ctx context.Context, key sqlmem.ScopeKey) error {
	for _, c := range deletedColumns {
		if d.tableHasColumn(ctx, key, c.table, c.col) {
			continue
		}
		if err := d.exec(ctx, key, `ALTER TABLE `+c.table+` ADD COLUMN `+c.col+` `+c.typ); err != nil {
			// Another replica may have added it between the probe and the ALTER.
			if d.tableHasColumn(ctx, key, c.table, c.col) {
				continue
			}
			return err
		}
	}
	if err := d.exec(ctx, key, `CREATE INDEX IF NOT EXISTS documents_deleted_at ON documents(deleted_at)`); err != nil {
		return err
	}
	return d.exec(ctx, key, `CREATE INDEX IF NOT EXISTS chunks_deleted_at ON chunks(deleted_at)`)
}

// deleteMarkerColumns record what a soft delete changed beyond its own rows
// (RFC HW P2), so its restore can undo exactly that: the delete's time on the
// relations it expired because no live fact stated them any more, and on the
// facts it newly marked source-gone. A later change by anything else leaves a
// row the restore does not touch (see restoreDeleteMarks).
var deleteMarkerColumns = []struct{ table, col, typ string }{
	{"chunk_edges", "expired_by_delete", "BIGINT"},
	{"chunk_memory_meta", "gone_by_delete", "BIGINT"},
}

// migrateDeleteMarkers adds deleteMarkerColumns to a scope, new or old.
func (d *Document) migrateDeleteMarkers(ctx context.Context, key sqlmem.ScopeKey) error {
	for _, c := range deleteMarkerColumns {
		if d.tableHasColumn(ctx, key, c.table, c.col) {
			continue
		}
		if err := d.exec(ctx, key, `ALTER TABLE `+c.table+` ADD COLUMN `+c.col+` `+c.typ); err != nil {
			if d.tableHasColumn(ctx, key, c.table, c.col) {
				continue
			}
			return err
		}
	}
	return nil
}

// deletedShadowChunkTables are the plane's tables that hold a chunk's id (and so,
// in several, its text) in the named columns: a raw read hides their rows for a
// deleted chunk. Mirrors questionShadowFiltered's review of what each table holds.
var deletedShadowChunkTables = map[string][]string{
	"chunk_revisions":         {"chunk_id"},
	"chunk_tags":              {"chunk_id"},
	"chunk_layout":            {"chunk_id"},
	"chunk_assets":            {"chunk_id"},
	"chunk_memory_meta":       {"chunk_id"},
	"chunk_projection":        {"chunk_id"},
	"chunk_projection_anchor": {"chunk_id"},
	"chunk_annotations":       {"chunk_id"},
	"chunk_edges":             {"from_id", "to_id"},
	"chunk_edge_evidence":     {"chunk_id"},
	"document_renders":        {"root_chunk_id"},
}

// The document release tables (RFC IB) are deliberately on neither list: deleting a
// document does not touch the releases that hold it, which are the record a consumer
// asked to keep, so a raw read still shows a deleted document's recorded rows. Such a
// read already needs the whole scope to be readable (docACLChunkList).

// The sync binding tables (RFC IC) are on neither list either, for the opposite
// reason: deleting a document drops its binding and base in the same transaction
// (dropBindingTxn), so no row of a deleted document is left to hide. That
// includes its conflict records (RFC IC P3, document_sync_conflicts).

// deletedShadowDocumentTables hold a document's id.
var deletedShadowDocumentTables = map[string][]string{
	"document_tags": {"document_id"},
}

// deletedShadows wraps views (the question withholding's, or none) so a raw
// query_chunks statement also cannot see a deleted row: documents and chunks
// without their deleted rows, and the tables naming a chunk or document without
// the rows of a deleted one. nil extra work when nothing in the scope is deleted,
// which keeps a raw read exactly as it was until something is.
func (d *Document) deletedShadows(ctx context.Context, key sqlmem.ScopeKey, views []sqlmem.ShadowView) ([]sqlmem.ShadowView, error) {
	res, err := d.query(ctx, key, `SELECT 1 FROM chunks WHERE deleted_at IS NOT NULL
		UNION ALL SELECT 1 FROM documents WHERE deleted_at IS NOT NULL LIMIT 1`)
	if err != nil {
		return nil, err
	}
	if len(res.Rows) == 0 {
		return views, nil
	}
	cols, err := d.planeColumns(ctx, key)
	if err != nil {
		return nil, err
	}
	conds := map[string]func(base func(string) string) string{
		"documents": func(func(string) string) string { return "deleted_at IS NULL" },
		"chunks":    func(func(string) string) string { return "deleted_at IS NULL" },
	}
	for table, idCols := range deletedShadowChunkTables {
		idCols := idCols
		conds[table] = func(base func(string) string) string {
			gone := "(SELECT id FROM " + base("chunks") + " WHERE deleted_at IS NOT NULL)"
			parts := make([]string, len(idCols))
			for i, c := range idCols {
				parts[i] = "(" + c + " IS NULL OR " + c + " NOT IN " + gone + ")"
			}
			return strings.Join(parts, " AND ")
		}
	}
	for table, idCols := range deletedShadowDocumentTables {
		idCols := idCols
		conds[table] = func(base func(string) string) string {
			gone := "(SELECT id FROM " + base("documents") + " WHERE deleted_at IS NOT NULL)"
			parts := make([]string, len(idCols))
			for i, c := range idCols {
				parts[i] = "(" + c + " IS NULL OR " + c + " NOT IN " + gone + ")"
			}
			return strings.Join(parts, " AND ")
		}
	}
	byName := map[string]int{}
	out := append([]sqlmem.ShadowView{}, views...)
	for i, v := range out {
		byName[v.Name] = i
	}
	for table, cond := range conds {
		if _, ok := cols[table]; !ok {
			continue // a table this scope never made
		}
		table, cond := table, cond
		if i, ok := byName[table]; ok {
			inner := out[i].Select
			out[i] = sqlmem.ShadowView{Name: table, Select: func(base func(string) string) string {
				return "SELECT * FROM (" + inner(base) + ") hw_live WHERE " + cond(base)
			}}
			continue
		}
		out = append(out, sqlmem.ShadowView{Name: table, Select: func(base func(string) string) string {
			return "SELECT * FROM " + base(table) + " WHERE " + cond(base)
		}})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
