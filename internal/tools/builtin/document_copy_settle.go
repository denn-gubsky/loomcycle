package builtin

// document_copy_settle.go — a copy or move whose source changes while it runs.
//
// The copy reads a document's rows in one go and its bodies afterwards, one by
// one, and no lease holds the source still (owner ruling, code review
// 2026-11-29 F-5 follow-up: no per-chunk leases). An update_chunk landing in
// between leaves the target with an older row and a newer body, or, for a move,
// is lost with the source. So once the bodies are in, each chunk's source
// revision is read again; a chunk that moved, or that an update_chunk was
// writing, is copied again (row and body), a bounded number of times. A move
// removes its source only while every chunk is still at the revision the target
// holds, checked inside the removal's transaction.

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// chunkUpdateLeaseName is the lease holdChunkUpdateLease takes on chunkID.
func chunkUpdateLeaseName(chunkID string) string {
	return principalLeasePrefix + "chunk-update:" + chunkID
}

// copySettleRetries bounds how often a chunk that keeps changing is copied again.
const copySettleRetries = 3

// chunkState is a source chunk's revision, and whether an update_chunk of it is
// between its revision claim and its body write (it holds the chunk's lease).
type chunkState struct {
	rev     int
	present bool
	leased  bool
}

// sourceChunkState reads ids' revisions and update leases in key. A failed read
// gives an empty state, which settles nothing: the chunk is copied again, then
// reported.
func (d *Document) sourceChunkState(ctx context.Context, key sqlmem.ScopeKey, ids []string) map[string]chunkState {
	out := map[string]chunkState{}
	for _, batch := range batchesOf(ids, copyBatch) {
		res, err := d.query(ctx, key, `SELECT id, revision FROM chunks WHERE id IN (`+placeholders(len(batch))+`)`, anySlice(batch)...)
		if err != nil {
			return map[string]chunkState{}
		}
		for _, r := range res.Rows {
			out[asStr(r[0])] = chunkState{rev: asInt(r[1]), present: true}
		}
		names := make([]any, len(batch))
		for i, id := range batch {
			names[i] = chunkUpdateLeaseName(id)
		}
		res, err = d.query(ctx, key, `SELECT name FROM document_leases WHERE expires_at > ? AND name IN (`+placeholders(len(batch))+`)`,
			append([]any{time.Now().UnixNano()}, names...)...)
		if err != nil {
			return map[string]chunkState{}
		}
		for _, r := range res.Rows {
			id := strings.TrimPrefix(asStr(r[0]), chunkUpdateLeaseName(""))
			s := out[id]
			s.leased = true
			out[id] = s
		}
	}
	return out
}

// settleCopiedChunks copies again each chunk of doc whose source changed since pre
// (read before its row was copied), or was being updated, until the target's row
// and body agree with one source revision. A chunk still changing after
// copySettleRetries counts as a body failure; a move then keeps the document's
// source (moveVerified reads failedDocs).
func (d *Document) settleCopiedChunks(ctx context.Context, p *copyPlan, doc *copyDoc, pre map[string]chunkState) {
	if doc.copiedRev == nil {
		doc.copiedRev = map[string]int{}
	}
	dirty := d.unsettledChunks(ctx, p, doc, doc.chunks, pre)
	for attempt := 1; len(dirty) > 0 && attempt <= copySettleRetries; attempt++ {
		select {
		case <-ctx.Done():
			attempt = copySettleRetries
			continue
		case <-time.After(time.Duration(attempt) * 25 * time.Millisecond):
		}
		pre = d.sourceChunkState(ctx, p.src, dirty)
		if err := d.recopyChunkRows(ctx, p, doc, dirty); err != nil {
			slog.WarnContext(ctx, "document copy: a changed chunk's rows could not be copied again", "document_id", doc.id, "move", p.move)
			continue
		}
		d.copyDocumentBodies(ctx, p, doc, dirty)
		dirty = d.unsettledChunks(ctx, p, doc, dirty, pre)
	}
	if len(dirty) > 0 {
		p.bodyFailures += len(dirty)
		p.failDoc(doc.id, fmt.Sprintf("chunk %s changed while it was copied; run the call again", dirty[0]))
		slog.WarnContext(ctx, "document copy: chunks kept changing while they were copied", "document_id", doc.id, "chunks", len(dirty), "move", p.move)
	}
}

// resettleMovedChunks runs settleCopiedChunks again over a move's document, just
// before its source is checked and removed: a chunk updated after its document was
// settled (while the move copied later members) is carried rather than refused.
func (d *Document) resettleMovedChunks(ctx context.Context, p *copyPlan, doc *copyDoc) {
	if p.failedDocs[doc.id] != "" || doc.copiedRev == nil {
		return
	}
	pre := map[string]chunkState{}
	for c, rev := range doc.copiedRev {
		pre[c] = chunkState{rev: rev, present: true}
	}
	d.settleCopiedChunks(ctx, p, doc, pre)
}

// unsettledChunks is the chunks of ids whose target row and body may not agree:
// the source revision moved since pre, an update was writing it at either read,
// or the target row holds another revision. The others are recorded in
// doc.copiedRev.
func (d *Document) unsettledChunks(ctx context.Context, p *copyPlan, doc *copyDoc, ids []string, pre map[string]chunkState) []string {
	post := d.sourceChunkState(ctx, p.src, ids)
	targets := make([]string, 0, len(ids))
	for _, c := range ids {
		targets = append(targets, p.chunkMap[c])
	}
	held := d.sourceChunkState(ctx, p.dst, targets)
	var dirty []string
	for _, c := range ids {
		a, b, t := pre[c], post[c], held[p.chunkMap[c]]
		if !a.present || !b.present || !t.present || a.leased || b.leased || a.rev != b.rev || t.rev != b.rev {
			dirty = append(dirty, c)
			continue
		}
		doc.copiedRev[c] = b.rev
	}
	return dirty
}

// recopyChunkRows writes ids' rows again in the target, as copyDocumentRows wrote
// them: the chunk row updated in place (its children and edges point at it), the
// chunk-keyed tables replaced, and the documents row when one of them is the root.
func (d *Document) recopyChunkRows(ctx context.Context, p *copyPlan, doc *copyDoc, ids []string) error {
	chunkRemap := func(v any) any { return remapID(v, p.chunkMap) }
	docRemap := func(v any) any { return remapID(v, map[string]string{doc.id: doc.newID}) }
	root := ""
	if res, err := d.query(ctx, p.src, `SELECT root_chunk_id FROM documents WHERE documents.deleted_at IS NULL AND id = ?`, doc.id); err == nil && len(res.Rows) > 0 {
		root = asStr(res.Rows[0][0])
	}
	keyed := []copyTable{
		{"chunk_tags", `chunk_id = ?`, "chunk_id, tag", map[string]func(any) any{"chunk_id": chunkRemap}},
		{"chunk_revisions", `chunk_id = ?`, "chunk_id, revision", map[string]func(any) any{"chunk_id": chunkRemap}},
		{"chunk_layout", `chunk_id = ?`, "chunk_id", map[string]func(any) any{"chunk_id": chunkRemap}},
		{"chunk_annotations", `chunk_id = ?`, "chunk_id, level", map[string]func(any) any{"chunk_id": chunkRemap}},
		{"chunk_assets", `chunk_id = ?`, "chunk_id", map[string]func(any) any{"chunk_id": chunkRemap, "bytes": func(v any) any { return asBytes(v) }}},
	}
	// Every read before the target transaction opens (a SQLite scope has one
	// connection), as copyDocumentRows does.
	var stmts []copyInsert
	for _, c := range ids {
		nc := p.chunkMap[c]
		rows, err := d.readTableRows(ctx, p.src, p.dst, copyTable{"chunks", `id = ?`, "id",
			map[string]func(any) any{"id": chunkRemap, "document_id": docRemap, "parent_id": chunkRemap}}, c)
		if err != nil {
			return err
		}
		for _, r := range rows {
			stmts = append(stmts, updateFromInsert("chunks", "id", nc, r))
		}
		if c == root {
			rows, err := d.readTableRows(ctx, p.src, p.dst, copyTable{"documents", `id = ?`, "id",
				map[string]func(any) any{"id": docRemap, "root_chunk_id": chunkRemap}}, doc.id)
			if err != nil {
				return err
			}
			for _, r := range rows {
				stmts = append(stmts, updateFromInsert("documents", "id", doc.newID, r))
			}
		}
		for _, t := range keyed {
			rows, err := d.readTableRows(ctx, p.src, p.dst, t, c)
			if err != nil {
				return fmt.Errorf("%s: %w", t.name, err)
			}
			stmts = append(stmts, copyInsert{stmt: `DELETE FROM ` + t.name + ` WHERE chunk_id = ?`, vals: []any{nc}})
			stmts = append(stmts, rows...)
		}
	}
	return d.withSqlTxn(ctx, p.dst, func(txnID string) error {
		return execInserts(ctx, d, txnID, stmts)
	})
}

// updateFromInsert turns a row read for an insert into an update of the row
// keyed idCol = id, every other column set.
func updateFromInsert(table, idCol, id string, r copyInsert) copyInsert {
	sets := make([]string, 0, len(r.cols))
	vals := make([]any, 0, len(r.vals)+1)
	for i, c := range r.cols {
		if c == idCol {
			continue
		}
		sets = append(sets, c+` = ?`)
		vals = append(vals, r.vals[i])
	}
	return copyInsert{stmt: `UPDATE ` + table + ` SET ` + strings.Join(sets, ", ") + ` WHERE ` + idCol + ` = ?`, vals: append(vals, id)}
}

// sourceUnchangedSinceCopy is a move's recheck inside the transaction that removes
// a document's source: every chunk the source holds now must be one the target
// settled, at the revision it settled, with no update writing it. The chunk rows
// are locked first (a no-op update), so on Postgres an update_chunk claim cannot
// commit between this read and the delete; on SQLite the transaction already
// holds the scope's only writer.
func (d *Document) sourceUnchangedSinceCopy(ctx context.Context, docID string, copied map[string]int) func(txnID string, ids []string) error {
	return func(txnID string, ids []string) error {
		if err := d.execTxn(ctx, txnID, `UPDATE chunks SET revision = revision WHERE document_id = ?`, docID); err != nil {
			return err
		}
		res, err := d.queryTxn(ctx, txnID, `SELECT id, revision FROM chunks WHERE document_id = ?`, docID)
		if err != nil {
			return err
		}
		for _, r := range res.Rows {
			id := asStr(r[0])
			if rev, ok := copied[id]; !ok || rev != asInt(r[1]) {
				return fmt.Errorf("chunk %s changed after it was copied; nothing was removed, so run the move again", id)
			}
		}
		for _, batch := range batchesOf(ids, copyBatch) {
			names := make([]any, len(batch))
			for i, id := range batch {
				names[i] = chunkUpdateLeaseName(id)
			}
			res, err := d.queryTxn(ctx, txnID, `SELECT name FROM document_leases WHERE expires_at > ? AND name IN (`+placeholders(len(batch))+`)`,
				append([]any{time.Now().UnixNano()}, names...)...)
			if err != nil {
				return err
			}
			if len(res.Rows) > 0 {
				return fmt.Errorf("chunk %s is being updated; nothing was removed, so run the move again",
					strings.TrimPrefix(asStr(res.Rows[0][0]), chunkUpdateLeaseName("")))
			}
		}
		return nil
	}
}
