package builtin

// document_sync_head.go — RFC IC P3: the base keeps the document's head (its
// title and the text before its first section) beside its parts, so a sync
// can tell which side changed the title (RFC IC Q5: the title crosses) and
// merge it as it merges a part.

import (
	"context"
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// syncHeadAnchor is the base row of the document's head. No part's anchor is
// empty (anchorKeyer falls back to "part"), so the row cannot clash with one,
// and saveSyncBase / loadSyncBase leave it out.
const syncHeadAnchor = ""

// saveSyncHead records the head both sides agree on, as JSON in the base's
// text table, so it is shadowed and dropped with the rest of the base.
func (d *Document) saveSyncHead(ctx context.Context, key sqlmem.ScopeKey, docID, rootID string, head mdChunk) error {
	text, _ := json.Marshal(map[string]string{"title": head.title, "body": head.body})
	sha := sha256Hex(string(text))
	return d.withSqlTxn(ctx, key, func(txnID string) error {
		if err := d.execTxn(ctx, txnID, `DELETE FROM document_sync_base WHERE document_id = ? AND anchor = ?`, docID, syncHeadAnchor); err != nil {
			return err
		}
		if err := d.execTxn(ctx, txnID, `INSERT INTO document_sync_base_text (sha, body)
			SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM document_sync_base_text WHERE sha = ?)`, sha, string(text), sha); err != nil {
			return err
		}
		if err := d.execTxn(ctx, txnID, `INSERT INTO document_sync_base (document_id, anchor, stable_id, chunk_id, parent_anchor, ord, text_sha)
			VALUES (?, ?, ?, ?, NULL, -1, ?)`, docID, syncHeadAnchor, syncHeadAnchor, nullIfEmpty(rootID), sha); err != nil {
			return err
		}
		return d.execTxn(ctx, txnID, `DELETE FROM document_sync_base_text WHERE sha NOT IN (SELECT text_sha FROM document_sync_base)`)
	})
}

// loadSyncHead reads the head the base records; ok is false when it records
// none (a base taken before P3, or no base yet).
func (d *Document) loadSyncHead(ctx context.Context, key sqlmem.ScopeKey, docID string) (mdChunk, bool, error) {
	res, err := d.query(ctx, key, `SELECT t.body FROM document_sync_base b JOIN document_sync_base_text t ON t.sha = b.text_sha
		WHERE b.document_id = ? AND b.anchor = ?`, docID, syncHeadAnchor)
	if err != nil || len(res.Rows) == 0 {
		return mdChunk{}, false, err
	}
	var h struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if json.Unmarshal([]byte(asStr(res.Rows[0][0])), &h) != nil {
		return mdChunk{}, false, nil
	}
	return mdChunk{title: h.Title, body: h.Body}, true, nil
}

// setSyncBasePart records body as what both sides agree a base part holds: a
// resolved conflict's chosen text (document_sync_conflicts.go). A part the base
// does not hold is left alone.
func (d *Document) setSyncBasePart(ctx context.Context, key sqlmem.ScopeKey, docID, anchor, body string) error {
	sha := sha256Hex(body)
	return d.withSqlTxn(ctx, key, func(txnID string) error {
		if err := d.execTxn(ctx, txnID, `INSERT INTO document_sync_base_text (sha, body)
			SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM document_sync_base_text WHERE sha = ?)`, sha, body, sha); err != nil {
			return err
		}
		if err := d.execTxn(ctx, txnID, `UPDATE document_sync_base SET text_sha = ? WHERE document_id = ? AND anchor = ?`, sha, docID, anchor); err != nil {
			return err
		}
		return d.execTxn(ctx, txnID, `DELETE FROM document_sync_base_text WHERE sha NOT IN (SELECT text_sha FROM document_sync_base)`)
	})
}
