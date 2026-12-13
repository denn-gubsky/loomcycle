package builtin

// document_soft_delete.go — RFC HW P1b: a caller's delete_document and
// delete_chunk mark rows deleted instead of removing them, so a restore (P2) can
// bring them back until the retention sweep removes them for good.
//
// What a mark does, in one transaction:
//   - deleted_at / deleted_by on the document row and its live chunks (a chunk
//     deleted earlier on its own keeps its own deleted_at, so a restore of the
//     document leaves it deleted);
//   - the unique keys of each marked chunk move aside (natural_key,
//     identity_key, work_key → deleted_*), so a fresh row can take the key and
//     every key lookup sees only live chunks (RFC HW Q10);
//   - a document's Path names are recorded on its row (deleted_paths) and, after
//     commit, removed from the Path tree (RFC HW Q9).
//
// After commit, the chunks' embeddings and derived search units are dropped
// (RFC HW Q3) and their annotations leave the annotation index. Nothing else is
// removed: bodies, revisions, tags, side rows and edges stay, and every read
// skips them (P1a's filters; edge reads through statementVisibility).
//
// What stays hard (RFC HW Q11, Q12): the runtime's own internal removals
// (withHardRemoval) and the operator's off-run delete_document purge:true.

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// errSoftDeleteTooWide refuses a delete whose subtree has a level wider than the
// plane's row cap, as the hard cascade refuses it: a child left unread would stay
// live under a deleted parent.
var errSoftDeleteTooWide = errors.New("subtree too wide to delete safely (a level exceeds the row cap) — delete children in smaller batches first")

type hardRemovalKey struct{}

// withHardRemoval marks a delete the runtime makes itself — a move's source, an
// ontology job, the annotation pass — which removes for good, as before soft
// delete: each has its own undo (the copy in the target scope, the ontology plan
// and rollback, the pass recomputing). Never set from a caller's input.
func withHardRemoval(ctx context.Context) context.Context {
	return context.WithValue(ctx, hardRemovalKey{}, true)
}

func hardRemoval(ctx context.Context) bool {
	v, _ := ctx.Value(hardRemovalKey{}).(bool)
	return v
}

// softDeleteActor is who deleted, as chunk_revisions.actor records a writer.
func softDeleteActor(ctx context.Context) string {
	return tools.RunIdentity(ctx).UserID
}

// namesOfDocument lists the Path names pointing at a document, best-effort:
// a listing fault records none and leaves the names in place.
func (d *Document) namesOfDocument(ctx context.Context, key sqlmem.ScopeKey, docID string) []store.DirentRow {
	rows, err := d.Store.DirentListUnder(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), "/")
	if err != nil {
		return nil
	}
	var out []store.DirentRow
	for _, r := range rows {
		if r.Kind != "document" {
			continue
		}
		var ref struct {
			DocumentID string `json:"document_id"`
		}
		_ = json.Unmarshal(r.ResourceRef, &ref)
		if ref.DocumentID == docID {
			out = append(out, r)
		}
	}
	return out
}

// markChunksDeleted marks ids deleted at now and moves their unique keys aside,
// inside txnID. Only live rows change, so a row deleted earlier keeps its time.
func (d *Document) markChunksDeleted(ctx context.Context, txnID string, ids []string, now int64, actor string) error {
	for _, batch := range batchIDs(ids, graphIDBatch) {
		if len(batch) == 0 {
			continue
		}
		marks := placeholders(len(batch))
		args := make([]any, 0, len(batch))
		for _, id := range batch {
			args = append(args, id)
		}
		if err := d.execTxn(ctx, txnID, `UPDATE chunk_memory_meta SET deleted_natural_key = natural_key, natural_key = NULL
			WHERE chunk_id IN (`+marks+`) AND natural_key IS NOT NULL
			  AND chunk_id IN (SELECT id FROM chunks WHERE chunks.deleted_at IS NULL)`, args...); err != nil {
			return err
		}
		if err := d.execTxn(ctx, txnID, `UPDATE chunks SET deleted_identity_key = identity_key, identity_key = NULL
			WHERE id IN (`+marks+`) AND identity_key IS NOT NULL AND deleted_at IS NULL`, args...); err != nil {
			return err
		}
		if err := d.execTxn(ctx, txnID, `UPDATE chunks SET deleted_work_key = work_key, work_key = NULL
			WHERE id IN (`+marks+`) AND work_key IS NOT NULL AND deleted_at IS NULL`, args...); err != nil {
			return err
		}
		markArgs := append([]any{now, actor}, args...)
		if err := d.execTxn(ctx, txnID, `UPDATE chunks SET deleted_at = ?, deleted_by = ?
			WHERE id IN (`+marks+`) AND deleted_at IS NULL`, markArgs...); err != nil {
			return err
		}
	}
	return nil
}

// dropSearchOf takes marked chunks out of every search after commit: their body
// embeddings, their derived units and their annotations' index rows. Best-effort,
// like the hard delete's body cleanup; a restore re-embeds (RFC HW Q3).
func (d *Document) dropSearchOf(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, ids []string) {
	tenant, scopeID := direntTenant(ctx), docMemScopeID(mscope, key)
	for _, id := range ids {
		_ = d.Store.MemoryEmbedDelete(ctx, tenant, mscope, scopeID, chunkBodyKey(id))
		d.deleteUnitsOf(ctx, tenant, mscope, scopeID, id)
	}
	d.unindexAnnotations(ctx, key, mscope, ids)
}

// softDeleteDocument marks a document and its live chunks deleted (see the file
// comment) and returns how many chunks it marked. recheck runs inside the
// transaction once the chunk ids are read, as removeDocumentChecked's does.
func (d *Document) softDeleteDocument(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string,
	recheck func(txnID string, ids []string) error) (int, error) {
	names := d.namesOfDocument(ctx, key, docID)
	paths := make([]string, 0, len(names))
	for _, r := range names {
		paths = append(paths, r.ParentPath+r.Name)
	}
	pathsJSON, err := json.Marshal(paths)
	if err != nil {
		return 0, err
	}
	now, actor := time.Now().UnixNano(), softDeleteActor(ctx)
	txErr := d.withSqlTxn(ctx, key, func(txnID string) error {
		if recheck != nil {
			// The ontology guard's recheck reads the ids it is given; an ontology
			// document is far below the row cap, and a truncated read only ever
			// under-asks for a document that is not one.
			res, err := d.queryTxn(ctx, txnID, `SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?`, docID)
			if err != nil {
				return err
			}
			ids := make([]string, 0, len(res.Rows))
			for _, r := range res.Rows {
				ids = append(ids, asStr(r[0]))
			}
			if err := recheck(txnID, ids); err != nil {
				return err
			}
		}
		if err := d.execTxn(ctx, txnID, `UPDATE documents SET deleted_at = ?, deleted_by = ?, deleted_paths = ?
			WHERE id = ? AND deleted_at IS NULL`, now, actor, string(pathsJSON), docID); err != nil {
			return err
		}
		// By document, not by an id list: a read of the ids is capped at the plane's
		// row limit, and a chunk left live under a deleted document would still be
		// found by every chunk-level read.
		live := `SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND document_id = ?`
		// What the hard delete does for the facts and relations that rest on these
		// chunks, done here too: a fact derived from their text keeps its quote and
		// is marked source-gone, and a consolidator's relation no live fact states
		// any more expires. A deleted chunk is not a source anyone can read.
		if err := d.snapshotDerivedQuotesAt(ctx, txnID, now, `{col} IN (`+live+`)`, docID); err != nil {
			return err
		}
		if err := d.expireUnsupportedRelationsAt(ctx, key, txnID, "", now, `{col} IN (`+live+`)`, docID); err != nil {
			return err
		}
		if err := d.execTxn(ctx, txnID, `UPDATE chunk_memory_meta SET deleted_natural_key = natural_key, natural_key = NULL
			WHERE natural_key IS NOT NULL AND chunk_id IN (`+live+`)`, docID); err != nil {
			return err
		}
		if err := d.execTxn(ctx, txnID, `UPDATE chunks SET deleted_identity_key = identity_key, identity_key = NULL
			WHERE document_id = ? AND identity_key IS NOT NULL AND deleted_at IS NULL`, docID); err != nil {
			return err
		}
		if err := d.execTxn(ctx, txnID, `UPDATE chunks SET deleted_work_key = work_key, work_key = NULL
			WHERE document_id = ? AND work_key IS NOT NULL AND deleted_at IS NULL`, docID); err != nil {
			return err
		}
		// A deleted document ends its binding (RFC IC Q6); restoring it does not
		// bring the binding back, so no raw read finds a binding to a deleted one.
		if err := d.dropBindingTxn(ctx, txnID, docID); err != nil {
			return err
		}
		return d.execTxn(ctx, txnID, `UPDATE chunks SET deleted_at = ?, deleted_by = ?
			WHERE document_id = ? AND deleted_at IS NULL`, now, actor, docID)
	})
	if txErr != nil {
		return 0, txErr
	}
	ids, err := d.chunksMarkedAt(ctx, key, docID, now)
	if err != nil {
		// Marked and committed: the delete stands. Only the search drop is missed,
		// and a hit on a deleted chunk is still hidden by the read filters.
		ids = nil
	}
	for _, r := range names {
		_, _ = deleteDirent(ctx, d.Store, direntTenant(ctx), key.Scope, direntScopeID(key), r.ParentPath, r.Name)
	}
	d.dropSearchOf(ctx, key, mscope, ids)
	d.recordChunksDeleted(ctx, key, mscope, docID, ids)
	return len(ids), nil
}

// chunksMarkedAt lists, page by page, the chunks of a document this delete marked
// (deleted_at = at): every one, past the plane's row cap.
func (d *Document) chunksMarkedAt(ctx context.Context, key sqlmem.ScopeKey, docID string, at int64) ([]string, error) {
	var ids []string
	after := ""
	for {
		res, err := d.query(ctx, key, `SELECT id FROM chunks WHERE document_id = ? AND deleted_at = ? AND id > ? ORDER BY id LIMIT 500`, docID, at, after)
		if err != nil {
			return ids, err
		}
		for _, r := range res.Rows {
			ids = append(ids, asStr(r[0]))
		}
		if len(res.Rows) < 500 {
			return ids, nil
		}
		after = ids[len(ids)-1]
	}
}

// softDeleteChunk marks a chunk and its live descendants deleted (see the file
// comment). The ontology guard's check is re-asserted inside the transaction, as
// the hard cascade does. changed reports a recheck refusal's reason.
func (d *Document) softDeleteChunk(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID, chunkID string,
	ontCheck *ontologyDeleteCheck) (n int, changed string, err error) {
	now, actor := time.Now().UnixNano(), softDeleteActor(ctx)
	var ids []string
	err = d.withSqlTxn(ctx, key, func(txnID string) error {
		ids = []string{chunkID}
		visited := map[string]bool{chunkID: true}
		frontier := []string{chunkID}
		for len(frontier) > 0 {
			var next []string
			for _, pid := range frontier {
				res, qerr := d.queryTxn(ctx, txnID, `SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND parent_id = ?`, pid)
				if qerr != nil {
					return qerr
				}
				// Fail closed, as the hard cascade does: an unseen child would stay
				// live under a deleted parent.
				if res.Truncated {
					return errSoftDeleteTooWide
				}
				for _, r := range res.Rows {
					cid := asStr(r[0])
					if !visited[cid] {
						visited[cid] = true
						ids = append(ids, cid)
						next = append(next, cid)
					}
				}
			}
			frontier = next
		}
		why, rerr := d.ontologyDeleteRecheck(ctx, txnID, ontCheck, ids)
		if rerr != nil {
			return rerr
		}
		if why != "" {
			changed = why
			return errOntologyChangedTxn
		}
		// As softDeleteDocument: facts derived from these chunks keep their quotes,
		// and relations only they stated expire.
		for _, batch := range batchIDs(ids, graphIDBatch) {
			if len(batch) == 0 {
				continue
			}
			args := make([]any, 0, len(batch))
			for _, id := range batch {
				args = append(args, id)
			}
			in := `{col} IN (` + placeholders(len(batch)) + `)`
			if err := d.snapshotDerivedQuotesAt(ctx, txnID, now, in, args...); err != nil {
				return err
			}
			if err := d.expireUnsupportedRelationsAt(ctx, key, txnID, "", now, in, args...); err != nil {
				return err
			}
		}
		return d.markChunksDeleted(ctx, txnID, ids, now, actor)
	})
	if err != nil {
		return 0, changed, err
	}
	d.dropSearchOf(ctx, key, mscope, ids)
	d.recordChunksDeleted(ctx, key, mscope, docID, ids)
	return len(ids), "", nil
}

// recordChunksDeleted appends the document.chunk.deleted change rows a hard
// delete's body removal records, so a viewer following the document's change
// feed hears of the delete: a soft delete keeps the body, so no keyed delete
// happens for the change capture to see. Best-effort; nothing when capture is off.
func (d *Document) recordChunksDeleted(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string, ids []string) {
	rec, ok := d.Store.(documentChangeRecorder)
	if !ok {
		return
	}
	for _, id := range ids {
		rec.RecordDocumentChange(ctx, store.MemoryChange{
			TenantID:   direntTenant(ctx),
			Type:       store.DocumentChangeDeleted,
			Scope:      mscope,
			ScopeID:    docMemScopeID(mscope, key),
			ChunkID:    id,
			DocumentID: docID,
		})
	}
}

// chunkDeleted reports whether a chunk row exists and is marked deleted. A chunk
// with no row at all answers false: what reads of it did before soft delete stays.
func (d *Document) chunkDeleted(ctx context.Context, key sqlmem.ScopeKey, id string) (bool, error) {
	res, err := d.query(ctx, key, `SELECT 1 FROM chunks WHERE id = ? AND deleted_at IS NOT NULL LIMIT 1`, id)
	if err != nil {
		return false, err
	}
	return len(res.Rows) > 0, nil
}
