package builtin

// document_restore.go — RFC HW P2: restore_document and list_deleted.
//
// A caller's delete marks rows deleted (document_soft_delete.go). restore_document
// undoes one delete: the rows it marked (the same deleted_at), the unique keys and
// Path names it set aside, the relations it expired and the facts it marked
// source-gone (the markers soft delete records), and the search index it dropped.
// list_deleted shows what is still inside the retention window.
//
// Who may restore (RFC HW §3.3, Q1): off-run, the scope's owner (the user, for
// the user scope), the tenant's operator and the admin; in a run, only an agent
// holding the scope in restore_scopes. A run holding Document in read or
// no_delete mode is refused at dispatch, whatever its grant (toolmode_delete.go).
//
// These statements read deleted rows by design; internal/archtest/document_deleted_census_test.go
// allows this file whole.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// deletedRetention is how long a deleted row stays restorable here.
func (d *Document) deletedRetention() time.Duration {
	if d.Cfg != nil {
		return d.Cfg.Storage.DeletedRetention()
	}
	return config.DefaultDeletedRetentionDays * 24 * time.Hour
}

// restoreRefusal is the authority check for restore_document, or nil.
func restoreRefusal(ctx context.Context, key sqlmem.ScopeKey) *tools.Result {
	if tools.IsOffRunPlane(ctx) {
		if callerDecidesIn(ctx, key) {
			return nil
		}
		r := errPermission("restore_document: off-run, only the scope's owner, the tenant's operator or the admin restores a deleted document",
			"Ask the owner of this scope, or an operator, to restore it.")
		return &r
	}
	if tools.PolicyOf(ctx).Restore.Allows(key.Scope) {
		return nil
	}
	r := errPermission(fmt.Sprintf("restore_document: this run's agent holds no restore grant for the %s scope", key.Scope),
		"An operator grants it with the agent's restore_scopes, or restores the document off-run.")
	return &r
}

// deletedDocRow is a document row read whether deleted or not.
type deletedDocRow struct {
	id, title, root string
	deletedAt       int64
	deletedBy       string
	paths           []string
}

func (d *Document) readDocAnyState(ctx context.Context, key sqlmem.ScopeKey, docID string) (deletedDocRow, bool, error) {
	res, err := d.query(ctx, key, `SELECT id, title, root_chunk_id, deleted_at, coalesce(deleted_by, ''), coalesce(deleted_paths, '')
		FROM documents WHERE id = ? LIMIT 1`, docID)
	if err != nil || len(res.Rows) == 0 {
		return deletedDocRow{}, false, err
	}
	r := res.Rows[0]
	row := deletedDocRow{id: asStr(r[0]), title: asStr(r[1]), root: asStr(r[2]), deletedBy: asStr(r[4])}
	row.deletedAt, _ = asInt64(r[3])
	if raw := asStr(r[5]); raw != "" {
		_ = json.Unmarshal([]byte(raw), &row.paths)
	}
	return row, true, nil
}

// deletedDocByPath finds the most recently deleted document that was named at
// path when it was deleted.
func (d *Document) deletedDocByPath(ctx context.Context, key sqlmem.ScopeKey, path string) (string, error) {
	canonical, err := normalizePath(path)
	if err != nil {
		return "", err
	}
	res, err := d.query(ctx, key, `SELECT id, coalesce(deleted_paths, '') FROM documents
		WHERE deleted_at IS NOT NULL AND deleted_paths LIKE ? ORDER BY deleted_at DESC LIMIT 50`, "%"+canonical+"%")
	if err != nil {
		return "", err
	}
	for _, r := range res.Rows {
		var paths []string
		_ = json.Unmarshal([]byte(asStr(r[1])), &paths)
		for _, p := range paths {
			if p == canonical {
				return asStr(r[0]), nil
			}
		}
	}
	return "", nil
}

// restoreDocument is the restore_document op.
func (d *Document) restoreDocument(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	if r := restoreRefusal(ctx, key); r != nil {
		return *r, nil
	}
	if in.ChunkID != "" {
		return d.restoreChunk(ctx, key, mscope, in.ChunkID)
	}
	docID, newPath := in.ID, in.Path
	if docID == "" {
		docID = in.DocumentID
	}
	if docID == "" && in.Path != "" {
		id, err := d.deletedDocByPath(ctx, key, in.Path)
		if err != nil {
			return docFail("restore_document: ", err), nil
		}
		docID, newPath = id, ""
		if docID == "" {
			return errNotFound("restore_document: no deleted document was named "+in.Path, "List what can be restored with op=list_deleted."), nil
		}
	}
	if docID == "" {
		return errValidation("restore_document: missing required field: id (or path, or chunk_id)",
			"Pass `id`, a document_id from op=list_deleted."), nil
	}
	row, ok, err := d.readDocAnyState(ctx, key, docID)
	if err != nil {
		return errFrom("restore_document: "+err.Error(), err), nil
	}
	if !ok {
		return errNotFound("restore_document: no such document: "+docID, "List what can be restored with op=list_deleted."), nil
	}
	if row.deletedAt == 0 {
		return errValidation("restore_document: document "+docID+" is not deleted", ""), nil
	}
	names := row.paths
	if newPath != "" {
		names = []string{newPath}
	}
	if r := d.namesTaken(ctx, key, docID, names, "restore_document"); r != nil {
		return *r, nil
	}
	if r := d.keysTaken(ctx, key, `document_id = ?`, []any{docID}, row.deletedAt, "restore_document"); r != nil {
		return *r, nil
	}
	n := 0
	txErr := d.withSqlTxn(ctx, key, func(txnID string) error {
		// Re-read inside the transaction: a sweep or another restore since the read
		// above leaves nothing of this delete to bring back.
		res, err := d.queryTxn(ctx, txnID, `SELECT 1 FROM documents WHERE id = ? AND deleted_at = ?`, docID, row.deletedAt)
		if err != nil {
			return err
		}
		if len(res.Rows) == 0 {
			return errRestoreChanged
		}
		if n, err = d.unmarkRows(ctx, txnID, `document_id = ?`, []any{docID}, row.deletedAt); err != nil {
			return err
		}
		return d.execTxn(ctx, txnID, `UPDATE documents SET deleted_at = NULL, deleted_by = NULL, deleted_paths = NULL
			WHERE id = ? AND deleted_at = ?`, docID, row.deletedAt)
	})
	if txErr != nil {
		return restoreTxnFail(txErr), nil
	}
	restored := d.renameRestored(ctx, key, docID, names)
	d.afterRestore(ctx, key, mscope, docID, row.root, row.deletedAt)
	if subject, isSubject, err := d.subjectRootOf(ctx, key, docID, true); err == nil && isSubject {
		d.publishSubjectEvent(ctx, key, mscope, subjectEvent{Op: "adopted", NaturalKey: subject.NaturalKey, DocumentID: subject.DocumentID, RootChunkID: subject.RootChunkID})
	}
	return jsonResult(map[string]any{
		"restored": true, "document_id": docID, "chunks_restored": n, "paths": restored,
		"note": "derived search units are rebuilt by the next derive pass",
	})
}

// restoreChunk restores a chunk subtree deleted by delete_chunk in a live document.
func (d *Document) restoreChunk(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, chunkID string) (tools.Result, error) {
	res, err := d.query(ctx, key, `SELECT document_id, coalesce(parent_id, ''), deleted_at FROM chunks WHERE id = ? LIMIT 1`, chunkID)
	if err != nil {
		return errFrom("restore_document: "+err.Error(), err), nil
	}
	if len(res.Rows) == 0 {
		return errNotFound("restore_document: no such chunk: "+chunkID, "List what can be restored with op=list_deleted."), nil
	}
	docID, parentID := asStr(res.Rows[0][0]), asStr(res.Rows[0][1])
	at, _ := asInt64(res.Rows[0][2])
	if at == 0 {
		return errValidation("restore_document: chunk "+chunkID+" is not deleted", ""), nil
	}
	if doc, ok, err := d.readDocAnyState(ctx, key, docID); err != nil {
		return errFrom("restore_document: "+err.Error(), err), nil
	} else if !ok || doc.deletedAt != 0 {
		return errValidation("restore_document: chunk "+chunkID+" belongs to a deleted document: restore the document (id "+docID+")", ""), nil
	}
	if parentID != "" {
		if gone, err := d.chunkDeleted(ctx, key, parentID); err != nil {
			return errFrom("restore_document: "+err.Error(), err), nil
		} else if gone {
			return errValidation("restore_document: the parent of chunk "+chunkID+" is deleted too: restore the parent first ("+parentID+")", ""), nil
		}
	}
	if r := d.keysTaken(ctx, key, `document_id = ?`, []any{docID}, at, "restore_document"); r != nil {
		return *r, nil
	}
	n := 0
	txErr := d.withSqlTxn(ctx, key, func(txnID string) error {
		res, err := d.queryTxn(ctx, txnID, `SELECT 1 FROM chunks WHERE id = ? AND deleted_at = ?`, chunkID, at)
		if err != nil {
			return err
		}
		if len(res.Rows) == 0 {
			return errRestoreChanged
		}
		n, err = d.unmarkRows(ctx, txnID, `document_id = ?`, []any{docID}, at)
		return err
	})
	if txErr != nil {
		return restoreTxnFail(txErr), nil
	}
	d.afterRestore(ctx, key, mscope, docID, chunkID, at)
	d.publishChange(ctx, mscope, docMemScopeID(mscope, key), docID, "restore_document", chunkID)
	return jsonResult(map[string]any{
		"restored": true, "document_id": docID, "chunk_id": chunkID, "chunks_restored": n,
		"note": "derived search units are rebuilt by the next derive pass",
	})
}

// errRestoreChanged: the delete was swept or restored by someone else meanwhile.
var errRestoreChanged = fmt.Errorf("the delete changed while this restore ran (restored or removed meanwhile)")

func restoreTxnFail(err error) tools.Result {
	if err == errRestoreChanged {
		return errNotFound("restore_document: "+err.Error(), "List what can still be restored with op=list_deleted.")
	}
	return errFrom("restore_document: "+err.Error(), err)
}

// unmarkRows brings back the chunks matching where (args) that one delete marked
// (deleted_at = at): their unique keys first, then the rows, then what the delete
// changed beyond its rows. Returns how many chunks it brought back.
func (d *Document) unmarkRows(ctx context.Context, txnID, where string, args []any, at int64) (int, error) {
	sel := `SELECT id FROM chunks WHERE ` + where + ` AND deleted_at = ?`
	selArgs := append(append([]any{}, args...), at)
	res, err := d.queryTxn(ctx, txnID, `SELECT count(*) FROM chunks WHERE `+where+` AND deleted_at = ?`, selArgs...)
	if err != nil {
		return 0, err
	}
	n := 0
	if len(res.Rows) > 0 {
		n = asInt(res.Rows[0][0])
	}
	if err := d.execTxn(ctx, txnID, `UPDATE chunk_memory_meta SET natural_key = deleted_natural_key, deleted_natural_key = NULL
		WHERE deleted_natural_key IS NOT NULL AND chunk_id IN (`+sel+`)`, selArgs...); err != nil {
		return 0, err
	}
	for _, col := range []string{"identity_key", "work_key"} {
		if err := d.execTxn(ctx, txnID, `UPDATE chunks SET `+col+` = deleted_`+col+`, deleted_`+col+` = NULL
			WHERE `+where+` AND deleted_at = ? AND deleted_`+col+` IS NOT NULL`, selArgs...); err != nil {
			return 0, err
		}
	}
	if err := d.execTxn(ctx, txnID, `UPDATE chunks SET deleted_at = NULL, deleted_by = NULL WHERE `+where+` AND deleted_at = ?`, selArgs...); err != nil {
		return 0, err
	}
	return n, d.restoreDeleteMarks(ctx, txnID, at)
}

// restoreDeleteMarks undoes what the delete at `at` changed beyond its own rows
// (RFC HW P2, designer's choice for the owner to confirm): the relations it
// expired because no live fact stated them any more, and the facts it newly
// marked source-gone. Only rows still exactly as that delete left them: a
// relation re-expired, revived or ruled since carries another expired_at, and a
// fact marked again by another delete lost its marker (snapshotDerivedQuotesAt).
func (d *Document) restoreDeleteMarks(ctx context.Context, txnID string, at int64) error {
	if err := d.execTxn(ctx, txnID, `UPDATE chunk_edges SET expired_at = NULL, expired_by_delete = NULL
		WHERE expired_by_delete = ? AND expired_at = ?`, at, at); err != nil {
		return err
	}
	return d.execTxn(ctx, txnID, `UPDATE chunk_memory_meta SET source_gone = 0, gone_by_delete = NULL
		WHERE gone_by_delete = ? AND source_gone = 1`, at)
}

// namesTaken refuses a restore when a name the document is to take back is held
// by another resource now; nil when every name is free (or already its own).
func (d *Document) namesTaken(ctx context.Context, key sqlmem.ScopeKey, docID string, names []string, op string) *tools.Result {
	var taken []string
	for _, p := range names {
		canonical, err := normalizePath(p)
		if err != nil {
			r := docFail(op+": ", err)
			return &r
		}
		parent, name, isRoot := splitPath(canonical)
		if isRoot {
			continue
		}
		row, err := d.Store.DirentGet(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), parent, name)
		if err != nil {
			continue // free
		}
		var ref struct {
			DocumentID string `json:"document_id"`
		}
		_ = json.Unmarshal(row.ResourceRef, &ref)
		if row.Kind != "document" || ref.DocumentID != docID {
			taken = append(taken, canonical)
		}
	}
	if len(taken) == 0 {
		return nil
	}
	r := errBusiness(fmt.Sprintf("%s: the name %s was taken by something else since the delete", op, strings.Join(taken, ", ")),
		"Pass `path` to restore the document under another name.")
	return &r
}

// keysTaken refuses a restore when a unique key the deleted rows set aside is
// held by a live row now; nil when every key is free.
func (d *Document) keysTaken(ctx context.Context, key sqlmem.ScopeKey, where string, args []any, at int64, op string) *tools.Result {
	selArgs := append(append([]any{}, args...), at)
	type keyCol struct{ held, live, table string }
	var taken []string
	for _, kc := range []keyCol{
		{`SELECT m.deleted_natural_key FROM chunk_memory_meta m WHERE m.deleted_natural_key IS NOT NULL
			AND m.chunk_id IN (SELECT id FROM chunks WHERE ` + where + ` AND deleted_at = ?)`, "natural_key", "chunk_memory_meta"},
		{`SELECT deleted_identity_key FROM chunks WHERE ` + where + ` AND deleted_at = ? AND deleted_identity_key IS NOT NULL`, "identity_key", "chunks"},
		{`SELECT deleted_work_key FROM chunks WHERE ` + where + ` AND deleted_at = ? AND deleted_work_key IS NOT NULL`, "work_key", "chunks"},
	} {
		res, err := d.query(ctx, key, kc.held, selArgs...)
		if err != nil {
			r := errFrom(op+": "+err.Error(), err)
			return &r
		}
		var keys []string
		for _, r := range res.Rows {
			keys = append(keys, asStr(r[0]))
		}
		for _, batch := range batchIDs(keys, graphIDBatch) {
			if len(batch) == 0 {
				continue
			}
			bargs := make([]any, 0, len(batch))
			for _, k := range batch {
				bargs = append(bargs, k)
			}
			hit, err := d.query(ctx, key, `SELECT `+kc.live+` FROM `+kc.table+` WHERE `+kc.live+` IN (`+placeholders(len(batch))+`)`, bargs...)
			if err != nil {
				r := errFrom(op+": "+err.Error(), err)
				return &r
			}
			for _, h := range hit.Rows {
				taken = append(taken, kc.live+" "+asStr(h[0]))
			}
		}
	}
	if len(taken) == 0 {
		return nil
	}
	sort.Strings(taken)
	if len(taken) > 10 {
		taken = append(taken[:10], fmt.Sprintf("and %d more", len(taken)-10))
	}
	r := errBusiness(fmt.Sprintf("%s: another chunk took %s since the delete", op, strings.Join(taken, ", ")),
		"Delete or rename the chunk that holds the key now, then restore again.")
	return &r
}

// renameRestored gives a restored document its names back; a name that fails is
// left out of the answer (the document stays reachable by id).
func (d *Document) renameRestored(ctx context.Context, key sqlmem.ScopeKey, docID string, names []string) []string {
	out := []string{}
	for _, p := range names {
		if canonical, err := d.registerDocDirent(ctx, key, docID, p); err == nil {
			out = append(out, canonical)
		}
	}
	return out
}

// afterRestore puts the restored chunks back in search and tells the change feed:
// the bodies are re-embedded (the delete dropped their vectors), the annotations
// re-indexed, and a document.chunk.updated row recorded per chunk. Best-effort,
// after commit, as the delete's own cleanup is.
func (d *Document) afterRestore(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID, topChunk string, at int64) {
	ids, _, err := d.subtreeChunks(ctx, key, topChunk)
	if err != nil {
		return
	}
	d.reindexSubtree(ctx, key, mscope, docID, topChunk)
	if recs, err := d.annotationRecordsFor(ctx, key, ids); err == nil {
		for _, byLevel := range recs {
			for _, rec := range byLevel {
				d.indexAnnotation(ctx, key, mscope, rec)
			}
		}
	}
	if rec, ok := d.Store.(documentChangeRecorder); ok {
		for _, id := range ids {
			rec.RecordDocumentChange(ctx, store.MemoryChange{
				TenantID: direntTenant(ctx), Type: store.DocumentChangeUpdated,
				Scope: mscope, ScopeID: docMemScopeID(mscope, key), ChunkID: id, DocumentID: docID,
			})
		}
	}
}

// listDeleted is the list_deleted op: the deleted documents, and the chunk
// subtrees deleted in live documents, still inside the retention window.
func (d *Document) listDeleted(ctx context.Context, key sqlmem.ScopeKey, in docInput) (tools.Result, error) {
	limit := in.Limit
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	window := d.deletedRetention()
	under := ""
	if in.UnderPath != "" {
		c, err := normalizePath(in.UnderPath)
		if err != nil {
			return docFail("list_deleted: ", err), nil
		}
		under = strings.TrimSuffix(c, "/") + "/"
	}
	// Q8: what each deletion holds until swept — its chunks, and the bytes of
	// their titles and stored revisions (revision 1 is the body as created, so
	// the sum covers the text and its history). Counted over the rows deleted
	// with it: the same deleted_at.
	res, err := d.query(ctx, key, `SELECT d.id, d.title, d.deleted_at, coalesce(d.deleted_by, ''), coalesce(d.deleted_paths, ''),
		`+deletedHeldColumns("d.id", "d.deleted_at")+`
		FROM documents d WHERE d.deleted_at IS NOT NULL ORDER BY d.deleted_at DESC LIMIT ?`, limit+1)
	if err != nil {
		return errFrom("list_deleted: "+err.Error(), err), nil
	}
	docs := []map[string]any{}
	for _, r := range res.Rows {
		var paths []string
		_ = json.Unmarshal([]byte(asStr(r[4])), &paths)
		if under != "" && !anyUnder(paths, under) {
			continue
		}
		at, _ := asInt64(r[2])
		n, _ := asInt64(r[5])
		held, _ := asInt64(r[6])
		docs = append(docs, map[string]any{
			"document_id": asStr(r[0]), "title": asStr(r[1]), "paths": paths,
			"deleted_at": at, "deleted_by": asStr(r[3]), "restorable_until": at + int64(window),
			"chunk_count": n, "held_bytes": held,
		})
	}
	truncated := len(res.Rows) > limit
	if len(docs) > limit {
		docs = docs[:limit]
	}
	chunks := []map[string]any{}
	if under == "" {
		cres, err := d.query(ctx, key, `SELECT c.id, c.document_id, c.title, c.deleted_at, coalesce(c.deleted_by, ''),
			`+deletedHeldColumns("c.document_id", "c.deleted_at")+`
			FROM chunks c JOIN documents doc ON doc.id = c.document_id
			WHERE c.deleted_at IS NOT NULL AND doc.deleted_at IS NULL
			  AND NOT EXISTS (SELECT 1 FROM chunks p WHERE p.id = c.parent_id AND p.deleted_at IS NOT NULL)
			ORDER BY c.deleted_at DESC LIMIT ?`, limit+1)
		if err != nil {
			return errFrom("list_deleted: "+err.Error(), err), nil
		}
		for i, r := range cres.Rows {
			if i == limit {
				truncated = true
				break
			}
			at, _ := asInt64(r[3])
			n, _ := asInt64(r[5])
			held, _ := asInt64(r[6])
			chunks = append(chunks, map[string]any{
				"chunk_id": asStr(r[0]), "document_id": asStr(r[1]), "title": asStr(r[2]),
				"deleted_at": at, "deleted_by": asStr(r[4]), "restorable_until": at + int64(window),
				"chunk_count": n, "held_bytes": held,
			})
		}
	}
	var total int64
	for _, e := range append(docs, chunks...) {
		total += e["held_bytes"].(int64)
	}
	return jsonResult(map[string]any{"documents": docs, "chunks": chunks, "truncated": truncated,
		"retention_days": int(window / (24 * time.Hour)), "held_bytes": total})
}

// deletedHeldColumns is two columns for a deletion of the document docCol at
// the instant atCol: how many chunks it deleted, and the bytes of their titles
// and revisions. Two subtrees of one document deleted at different instants
// are told apart by the instant. The sum is cast: Postgres sums to numeric.
func deletedHeldColumns(docCol, atCol string) string {
	return `(SELECT count(*) FROM chunks hc WHERE hc.document_id = ` + docCol + ` AND hc.deleted_at = ` + atCol + `),
		CAST((SELECT coalesce(sum(length(hc.title)), 0) + coalesce(sum((SELECT coalesce(sum(length(hr.body)), 0) FROM chunk_revisions hr WHERE hr.chunk_id = hc.id)), 0)
		   FROM chunks hc WHERE hc.document_id = ` + docCol + ` AND hc.deleted_at = ` + atCol + `) AS BIGINT)`
}

func anyUnder(paths []string, prefix string) bool {
	for _, p := range paths {
		if strings.HasPrefix(p, prefix) || p+"/" == prefix {
			return true
		}
	}
	return false
}
