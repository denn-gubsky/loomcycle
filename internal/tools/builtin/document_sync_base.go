package builtin

// document_sync_base.go — RFC IC P1: a binding's base, the document's parts as
// they were at the last sync, and the match of a text against it.
//
// A sync that moves changes both ways must tell "changed here" from "changed
// there", which needs what both sides looked like when they last agreed (RFC IC
// 3.2). The base keeps that per part: one row per part with the anchor and
// stable_id it was matched under and a hash of its text, and each text once by
// hash, in the shape RFC IB gives a release's bodies (ruling Q9). It lives in
// the scope's document plane beside its binding, and goes with it
// (dropBindingTxn).
//
// The match (matchAgainstBase) is reimport's matcher run without its writes:
// the incoming text is split into parts with the anchors import_md reimport
// assigns (incomingEditionParts), the base's parts stand in for the held ones,
// and matchEdition says, per incoming part, unchanged, moved, superseded or new,
// and which base parts no incoming part took. P1 writes no base on a peer
// binding (a peer reconciles keyed chunks, RFC IC 4); the text kinds of later
// phases take one after each sync and run this match twice, base against local
// and base against remote.

import (
	"context"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// documentSyncBaseDDL: one row per part of a bound document at its last sync.
// ord is the part's place in document order; parent_anchor its parent's anchor
// ("" under the root); chunk_id the local part it was taken from.
const documentSyncBaseDDL = `CREATE TABLE IF NOT EXISTS document_sync_base (
		document_id TEXT NOT NULL, anchor TEXT NOT NULL, stable_id TEXT NOT NULL, chunk_id TEXT,
		parent_anchor TEXT, ord INTEGER NOT NULL, text_sha TEXT NOT NULL,
		PRIMARY KEY (document_id, anchor))`

// documentSyncBaseShaDDL serves "which texts does any base still use".
const documentSyncBaseShaDDL = `CREATE INDEX IF NOT EXISTS document_sync_base_text_sha
		ON document_sync_base(text_sha)`

// documentSyncBaseTextDDL: each part text once, by its SHA-256.
const documentSyncBaseTextDDL = `CREATE TABLE IF NOT EXISTS document_sync_base_text (
		sha TEXT PRIMARY KEY, body TEXT NOT NULL)`

// saveSyncBase replaces a document's base with parts (in document order, each
// with its anchor; currentParts after assignAnchors gives them).
func (d *Document) saveSyncBase(ctx context.Context, key sqlmem.ScopeKey, docID string, parts []editionPart) error {
	anchorOf := make(map[string]string, len(parts))
	for _, p := range parts {
		anchorOf[p.id] = p.anchor
	}
	return d.withSqlTxn(ctx, key, func(txnID string) error {
		// The head row (anchor "") is saveSyncHead's.
		if err := d.execTxn(ctx, txnID, `DELETE FROM document_sync_base WHERE document_id = ? AND anchor <> ''`, docID); err != nil {
			return err
		}
		for i, p := range parts {
			sha := sha256Hex(p.body)
			if err := d.execTxn(ctx, txnID, `INSERT INTO document_sync_base_text (sha, body)
				SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM document_sync_base_text WHERE sha = ?)`, sha, p.body, sha); err != nil {
				return err
			}
			if err := d.execTxn(ctx, txnID, `INSERT INTO document_sync_base (document_id, anchor, stable_id, chunk_id, parent_anchor, ord, text_sha)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, docID, p.anchor, p.stableID, nullIfEmpty(p.id), nullIfEmpty(anchorOf[p.parentID]), i, sha); err != nil {
				return err
			}
		}
		return d.execTxn(ctx, txnID, `DELETE FROM document_sync_base_text WHERE sha NOT IN (SELECT text_sha FROM document_sync_base)`)
	})
}

// loadSyncBase reads a document's base as held parts, in document order. A
// part's id is the local chunk it was taken from, else its stable_id, so an
// incoming text that embeds a local id (an export with metadata) matches it.
func (d *Document) loadSyncBase(ctx context.Context, key sqlmem.ScopeKey, docID string) ([]editionPart, error) {
	res, err := d.query(ctx, key, `SELECT b.anchor, b.stable_id, COALESCE(b.chunk_id, ''), COALESCE(b.parent_anchor, ''), t.body
		FROM document_sync_base b JOIN document_sync_base_text t ON t.sha = b.text_sha
		WHERE b.document_id = ? AND b.anchor <> '' ORDER BY b.ord`, docID)
	if err != nil {
		return nil, err
	}
	out := make([]editionPart, 0, len(res.Rows))
	for _, r := range res.Rows {
		p := editionPart{anchor: asStr(r[0]), stableID: asStr(r[1]), id: asStr(r[2]), parentID: asStr(r[3]), body: asStr(r[4])}
		if p.id == "" {
			p.id = p.stableID
		}
		out = append(out, p)
	}
	return out, nil
}

// syncBaseMatch is a text matched against a base. Steps is index-aligned with
// Parts; Unmatched holds the base parts no part of the text took (removed on
// that side).
type syncBaseMatch struct {
	Parts     []incomingPart
	Steps     []editionStep
	Unmatched []editionPart
}

// matchAgainstBase matches a Markdown text against the document's stored base,
// writing nothing. The text's first heading is the document's title, as for
// import_md; its parts are keyed as reimport keys them.
func (d *Document) matchAgainstBase(ctx context.Context, key sqlmem.ScopeKey, docID, markdown string) (syncBaseMatch, error) {
	rootID, err := d.documentRootChunk(ctx, key, docID)
	if err != nil {
		return syncBaseMatch{}, err
	}
	base, err := d.loadSyncBase(ctx, key, docID)
	if err != nil {
		return syncBaseMatch{}, err
	}
	var chunks []mdChunk
	if strings.TrimSpace(markdown) != "" {
		chunks, _ = parseLoomMarkdown(markdown)
	}
	if len(chunks) > 0 {
		chunks = chunks[1:]
	}
	parts := d.incomingEditionParts(ctx, key, rootID, chunks)
	steps, matched := matchEdition(parts, base)
	m := syncBaseMatch{Parts: parts, Steps: steps}
	for _, p := range base {
		if !matched[p.id] {
			m.Unmatched = append(m.Unmatched, p)
		}
	}
	return m, nil
}
