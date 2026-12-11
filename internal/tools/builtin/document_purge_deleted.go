package builtin

// document_purge_deleted.go — RFC HW §3.4: removing for good the deleted
// documents and chunk subtrees whose retention window has passed. Called by the
// retention package's deleted sweeper (internal/retention/deleted.go), one scope
// at a time, a bounded number per pass.
//
// The hard removal is the existing cascade: removeDocumentChecked for a document,
// cascadeDeleteChunksCheck (the cascade delete_chunk and the content prune share)
// for a chunk subtree, so the rows removed are exactly the ones a hard delete
// removes. Each candidate's deleted_at is read again inside the deleting
// transaction: a document or chunk restored since the candidate list was read is
// left alone.
//
// These statements read deleted rows by design; the deleted census allows this
// file whole.

import (
	"context"
	"errors"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// purgeCtx is the context the sweep removes under. The sweeper's context has no
// run identity, and every body and name write of the cascade takes its tenant
// from one (direntTenant), so it is stamped here from the scope key, the way
// PruneEmptyDossiers derives it. A "default" key may hold its bodies under "" or
// "default" (bodyTenantsFor); the first is stamped and the rest cleaned after.
func purgeCtx(ctx context.Context, key sqlmem.ScopeKey) context.Context {
	return withHardRemoval(tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: bodyTenantsFor(key.Tenant)[0]}))
}

// PurgeDeleted removes for good up to limit deleted documents and chunk subtrees
// of one scope whose deleted_at is before cutoff (unix nanos). It returns how
// many it removed. A scope with no document tables holds nothing to remove and
// is not provisioned.
func (d *Document) PurgeDeleted(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, cutoff int64, limit int) (int, error) {
	if d.Store == nil || d.SqlMem == nil || limit <= 0 {
		return 0, nil
	}
	if absent, err := d.documentTablesAbsent(ctx, key); err != nil || absent {
		return 0, err
	}
	if !d.tableHasColumn(ctx, key, "documents", "deleted_at") {
		return 0, nil // a scope from before soft delete: nothing is deleted there
	}
	pctx := purgeCtx(ctx, key)
	removed := 0
	res, err := d.query(ctx, key, `SELECT id, deleted_at FROM documents WHERE deleted_at IS NOT NULL AND deleted_at < ?
		ORDER BY deleted_at LIMIT ?`, cutoff, limit)
	if err != nil {
		return 0, err
	}
	for _, r := range res.Rows {
		docID := asStr(r[0])
		at, _ := asInt64(r[1])
		ok, err := d.purgeDocument(pctx, key, mscope, docID, at)
		if err != nil {
			return removed, err
		}
		if ok {
			removed++
		}
	}
	if removed >= limit {
		return removed, nil
	}
	// The tops of chunk subtrees deleted in live documents (a deleted chunk under a
	// deleted parent goes with that parent).
	cres, err := d.query(ctx, key, `SELECT c.id, c.deleted_at FROM chunks c JOIN documents doc ON doc.id = c.document_id
		WHERE c.deleted_at IS NOT NULL AND c.deleted_at < ? AND doc.deleted_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM chunks p WHERE p.id = c.parent_id AND p.deleted_at IS NOT NULL)
		ORDER BY c.deleted_at LIMIT ?`, cutoff, limit-removed)
	if err != nil {
		return removed, err
	}
	for _, r := range cres.Rows {
		at, _ := asInt64(r[1])
		ok, err := d.purgeChunkSubtree(pctx, key, mscope, asStr(r[0]), at)
		if err != nil {
			return removed, err
		}
		if ok {
			removed++
		}
	}
	return removed, nil
}

// errPurgeRestored stops a purge whose candidate was restored (or changed) since
// it was listed. It rolls the transaction back and is not a failure.
var errPurgeRestored = errors.New("restored since it was listed")

// purgeDocument removes one deleted document for good, if it is still deleted at
// `at`. Reports whether it removed it.
func (d *Document) purgeDocument(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string, at int64) (bool, error) {
	ids, err := d.allChunkIDs(ctx, key, docID)
	if err != nil {
		return false, err
	}
	_, err = d.removeDocumentChecked(ctx, key, mscope, docID, func(txnID string, _ []string) error {
		res, err := d.queryTxn(ctx, txnID, `SELECT 1 FROM documents WHERE id = ? AND deleted_at = ?`, docID, at)
		if err != nil {
			return err
		}
		if len(res.Rows) == 0 {
			return errPurgeRestored
		}
		return nil
	})
	if errors.Is(err, errPurgeRestored) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// removeDocumentChecked cleaned the bodies under the stamped tenant; a
	// "default" scope may hold them under the other spelling too.
	for _, tenant := range bodyTenantsFor(key.Tenant)[1:] {
		for _, id := range ids {
			_, _ = d.deleteBody(ctx, docID, tenant, mscope, docMemScopeID(mscope, key), id)
			d.deleteUnitsOf(ctx, tenant, mscope, docMemScopeID(mscope, key), id)
		}
	}
	return true, nil
}

// allChunkIDs is every chunk of a document, deleted or not.
func (d *Document) allChunkIDs(ctx context.Context, key sqlmem.ScopeKey, docID string) ([]string, error) {
	res, err := d.query(ctx, key, `SELECT id FROM chunks WHERE document_id = ? ORDER BY id`, docID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(res.Rows))
	for _, r := range res.Rows {
		ids = append(ids, asStr(r[0]))
	}
	return ids, nil
}

// purgeChunkSubtree removes a deleted chunk and every chunk under it for good, if
// the top is still deleted at `at`. Reports whether it removed it.
func (d *Document) purgeChunkSubtree(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, top string, at int64) (bool, error) {
	ids := []string{top}
	seen := map[string]bool{top: true}
	frontier := []string{top}
	for len(frontier) > 0 {
		var next []string
		for _, pid := range frontier {
			res, err := d.query(ctx, key, `SELECT id FROM chunks WHERE parent_id = ?`, pid)
			if err != nil {
				return false, err
			}
			for _, r := range res.Rows {
				if id := asStr(r[0]); !seen[id] {
					seen[id] = true
					ids = append(ids, id)
					next = append(next, id)
				}
			}
		}
		frontier = next
	}
	// The top first, checked against `at`: restored since the listing, the whole
	// subtree stays. Every row under it must still be deleted when its own
	// transaction runs (a restore of the top brings back the rows it marked).
	n, err := d.cascadeDeleteChunksCheck(ctx, key, mscope, ids[:1], `SELECT 1 FROM chunks WHERE id = ? AND deleted_at = ?`, at)
	if err != nil || n == 0 {
		return false, err
	}
	if len(ids) > 1 {
		if _, err := d.cascadeDeleteChunksCheck(ctx, key, mscope, ids[1:], `SELECT 1 FROM chunks WHERE id = ? AND deleted_at IS NOT NULL`); err != nil {
			return true, err
		}
	}
	return true, nil
}
