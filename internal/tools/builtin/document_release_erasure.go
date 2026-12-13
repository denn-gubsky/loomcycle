package builtin

// document_release_erasure.go — RFC IB P1b: what a subject erasure and an operator's
// purge do to document releases (§3.6, Q9).
//
// A release is the consumer's record, so neither deletes one. Both REDACT the rows a
// release recorded of given documents, by the rule the ontology's releases follow
// (document_ontology_release_erasure.go):
//
//   - a row that holds the release's shape keeps its place: the document's row and its
//     chunks' rows (id, parent, position), an image's and a layout's row by chunk id.
//     Its JSON is cut to those columns plus title releaseErasedTitle, and its body_sha
//     becomes releaseErasedSHA, the mark a reader goes by (no sha256 is that string);
//   - a row whose key is its content goes: a tag, a chunk type, a Path name. So does a
//     row of any table this file does not list, which fails closed for a table a later
//     census adds;
//   - a statement with an end in those documents keeps its ends and kind, loses its
//     other columns, and every evidence quote becomes releaseErasedTitle, as does the
//     outside end's recorded title; a statement between other chunks keeps its row and
//     loses only the quotes taken from those documents;
//   - each (body, fields) and image no recorded row uses any more goes;
//   - each release changed is flagged redacted and keeps the content_version it
//     recorded, so its rows no longer hash to it.
//
// Erasure reaches the tenant scope and every agent scope of the tenant, matching the
// bound subjects' document ids (an agent scope holds one only after a move, which keeps
// ids). A user scope's releases go whole with the erased user's scope (DropScope).
//
// NOT REACHED, and said so in the erasure's report: an evidence row that cites the
// subject in another scope by natural key; and a take that read the documents before
// the redaction and writes after it. A take reads under its root's lease and writes
// under the store lease, which the redaction holds, so a take whose copy straddles the
// redaction records what it read. A re-run of the erasure redacts it.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// DocumentReleaseErasure is what a redaction did to a scope's document releases, or in
// a dry run would do. Counts only: an erasure's result reaches its audit record.
type DocumentReleaseErasure struct {
	// Rows is the recorded rows redacted or removed; Releases the releases changed;
	// Statements the recorded statements whose text was erased.
	Rows       int `json:"rows"`
	Releases   int `json:"releases"`
	Statements int `json:"statements"`
}

func (e *DocumentReleaseErasure) add(o DocumentReleaseErasure) {
	e.Rows += o.Rows
	e.Releases += o.Releases
	e.Statements += o.Statements
}

// releaseRowKept lists the tables whose recorded rows keep their place when redacted,
// and the columns each keeps. Every other table's rows are removed.
var releaseRowKept = map[string][]string{
	"documents":    {"id", "root_chunk_id"},
	"chunks":       {"id", "document_id", "parent_id", "position"},
	"chunk_assets": {"chunk_id"},
	"chunk_layout": {"chunk_id"},
}

// releaseTitled are the kept tables whose redacted row carries the erased title.
var releaseTitled = map[string]bool{"documents": true, "chunks": true}

// erasedReleaseRow is a recorded row's redacted JSON, or ok=false when the row goes.
func erasedReleaseRow(table, raw string) (string, bool) {
	cols, kept := releaseRowKept[table]
	if !kept {
		return "", false
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(raw), &m) // an unreadable row keeps nothing but the mark
	out := map[string]any{"erased": true}
	for _, c := range cols {
		if v, ok := m[c]; ok {
			out[c] = v
		}
	}
	if releaseTitled[table] {
		out["title"] = releaseErasedTitle
	}
	b, _ := json.Marshal(out)
	return string(b), true
}

// erasedReleaseEdge is a recorded statement with the text tied to the erased chunks
// erased; changed is false when there was none.
func erasedReleaseEdge(row, evidence, extID, extTitle string, erased map[string]bool) (newRow, newEvidence, newTitle string, changed bool) {
	var r map[string]any
	_ = json.Unmarshal([]byte(row), &r)
	endErased := erased[asStr(r["from_id"])] || erased[asStr(r["to_id"])]
	newRow, newTitle = row, extTitle
	if endErased {
		out := map[string]any{"erased": true}
		for _, c := range []string{"id", "from_id", "to_id", "kind"} {
			if v, ok := r[c]; ok {
				out[c] = v
			}
		}
		b, _ := json.Marshal(out)
		newRow = string(b)
	}
	if extID != "" && erased[extID] && extTitle != "" {
		newTitle = releaseErasedTitle
	}
	var items []map[string]any
	if json.Unmarshal([]byte(evidence), &items) != nil {
		items = nil
	}
	evChanged := false
	for i, it := range items {
		if !endErased && !erased[asStr(it["chunk_id"])] {
			continue
		}
		if it["erased"] == true {
			continue
		}
		out := map[string]any{"erased": true, "quote": releaseErasedTitle}
		for _, c := range []string{"id", "edge_id", "chunk_id"} {
			if v, ok := it[c]; ok {
				out[c] = v
			}
		}
		items[i], evChanged = out, true
	}
	newEvidence = evidence
	if evChanged {
		b, _ := json.Marshal(items)
		newEvidence = string(b)
	}
	return newRow, newEvidence, newTitle, newRow != row || newTitle != extTitle || evChanged
}

// releaseTablesAbsent reports whether the scope has no release tables, read without
// provisioning: a scope that never held a release has none to redact, and an erasure or
// a dry run must not create them.
func (d *Document) releaseTablesAbsent(ctx context.Context, key sqlmem.ScopeKey) (bool, error) {
	if absent, err := d.documentTablesAbsent(ctx, key); err != nil || absent {
		return absent, err
	}
	_, err := d.docSQL().Query(ctx, key, `SELECT 1 FROM document_releases WHERE 1=0`, nil)
	if schemaMissing(err) {
		return true, nil
	}
	return false, err
}

// pendingReleaseRow is one recorded row a redaction changes.
type pendingReleaseRow struct {
	release, table, rowKey, json string
}

// pendingReleaseEdge is one recorded statement a redaction changes.
type pendingReleaseEdge struct {
	release, edge, row, evidence, title string
}

// redactDocumentReleases redacts, in every release of the scope, the rows of docIDs and
// the statement text tied to their chunks (see the file comment); with dryRun it counts
// and writes nothing. Run again, it finds nothing left to rewrite and counts nothing.
//
// A RE-RUN FINISHES A CUT-OFF ONE. The rows and statements are written in batches,
// each its own transaction, so a redaction can stop after them and before the releases
// are flagged and the content nothing uses is removed (a lost lease, a store fault).
// That second half therefore never depends on there being anything left to rewrite: a
// live run flags every release holding a mark for these documents, already written or
// not, and always removes the unused bodies and images, which are the subject's text.
func (d *Document) redactDocumentReleases(ctx context.Context, key sqlmem.ScopeKey, docIDs []string, dryRun bool) (DocumentReleaseErasure, error) {
	var out DocumentReleaseErasure
	if len(docIDs) == 0 {
		return out, nil
	}
	if absent, err := d.releaseTablesAbsent(ctx, key); err != nil || absent {
		return out, err
	}
	var held *releaseLock
	if !dryRun {
		// The store lease: no take writes rows, and no delete removes bodies, meanwhile.
		var err error
		held, err = d.holdReleaseLock(ctx, key, "document_release_store", "", documentReleaseStoreLease,
			errDocumentReleaseBusy, errDocumentReleaseLeaseLost)
		if err != nil {
			return out, err
		}
		defer held.unlock()
	}
	// touched is every release holding these documents' rows or a statement tied to
	// their chunks, redacted now or before: the releases to flag.
	touched := map[string]bool{}
	rows, erased, err := d.releaseRowsToRedact(ctx, key, docIDs, touched)
	if err != nil {
		return out, err
	}
	edges, err := d.releaseEdgesToRedact(ctx, key, erased, touched)
	if err != nil {
		return out, err
	}
	releases := map[string]bool{}
	for _, r := range rows {
		releases[r.release] = true
	}
	for _, e := range edges {
		releases[e.release] = true
	}
	out = DocumentReleaseErasure{Rows: len(rows), Releases: len(releases), Statements: len(edges)}
	if dryRun {
		return out, nil
	}
	for start := 0; start < len(rows); start += documentReleaseBatch {
		batch := rows[start:min(start+documentReleaseBatch, len(rows))]
		if err := d.withSqlTxn(ctx, key, func(txnID string) error {
			for _, r := range batch {
				q, args := `DELETE FROM document_release_rows WHERE release_id = ? AND table_name = ? AND row_key = ?`, []any{r.release, r.table, r.rowKey}
				if r.json != "" {
					q = `UPDATE document_release_rows SET row_json = ?, body_sha = ?, asset_sha = NULL WHERE release_id = ? AND table_name = ? AND row_key = ?`
					args = append([]any{r.json, releaseErasedSHA}, args...)
				}
				if err := d.execTxn(ctx, txnID, q, args...); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return DocumentReleaseErasure{}, fmt.Errorf("redact recorded rows: %w", err)
		}
		if err := held.renew(ctx); err != nil {
			return DocumentReleaseErasure{}, err
		}
	}
	for start := 0; start < len(edges); start += documentReleaseBatch {
		batch := edges[start:min(start+documentReleaseBatch, len(edges))]
		if err := d.withSqlTxn(ctx, key, func(txnID string) error {
			for _, e := range batch {
				if err := d.execTxn(ctx, txnID, `UPDATE document_release_edges SET row_json = ?, evidence_json = ?, external_title = ?
					WHERE release_id = ? AND edge_id = ?`, e.row, e.evidence, nullIfEmpty(e.title), e.release, e.edge); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return DocumentReleaseErasure{}, fmt.Errorf("redact recorded statements: %w", err)
		}
		if err := held.renew(ctx); err != nil {
			return DocumentReleaseErasure{}, err
		}
	}
	if d.afterReleaseRedactWrites != nil {
		if err := d.afterReleaseRedactWrites(); err != nil {
			return DocumentReleaseErasure{}, err
		}
	}
	ids := make([]string, 0, len(touched))
	for id := range touched {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, batch := range batchesOf(ids, copyBatch) {
		if err := d.exec(ctx, key, `UPDATE document_releases SET redacted = 1 WHERE redacted = 0 AND id IN (`+placeholders(len(batch))+`)`, anySlice(batch)...); err != nil {
			return DocumentReleaseErasure{}, err
		}
	}
	// Always, not only when this run rewrote something: see the function comment.
	if err := d.removeUnusedReleaseContent(ctx, key); err != nil {
		return DocumentReleaseErasure{}, fmt.Errorf("remove the bodies only the redacted rows used: %w", err)
	}
	return out, nil
}

// releaseRowsToRedact reads the recorded rows of docIDs not yet redacted, each with
// its redacted JSON ("" when the row goes), and the chunk ids whose statement text is
// erased: the documents' chunks as any release recorded them and as the scope holds
// them now (a release that left a document out still names its chunks as outside ends).
// Every release holding a row of docIDs, redacted or not, is added to touched.
func (d *Document) releaseRowsToRedact(ctx context.Context, key sqlmem.ScopeKey, docIDs []string, touched map[string]bool) ([]pendingReleaseRow, map[string]bool, error) {
	var rows []pendingReleaseRow
	erased := map[string]bool{}
	for _, batch := range batchesOf(docIDs, copyBatch) {
		ph := placeholders(len(batch))
		if err := d.copyRows(ctx, key, `SELECT release_id, table_name, row_key, row_json, coalesce(body_sha, '') FROM document_release_rows
			WHERE document_id IN (`+ph+`)`, "release_id, table_name, row_key", anySlice(batch), func(_ []string, r []any) error {
			table, rowKey := asStr(r[1]), asStr(r[2])
			touched[asStr(r[0])] = true
			if table == "chunks" {
				erased[rowKey] = true
			}
			if asStr(r[4]) == releaseErasedSHA {
				return nil // redacted before
			}
			js, _ := erasedReleaseRow(table, asStr(r[3]))
			rows = append(rows, pendingReleaseRow{release: asStr(r[0]), table: table, rowKey: rowKey, json: js})
			return nil
		}); err != nil {
			return nil, nil, fmt.Errorf("document_release_rows: %w", err)
		}
		res, err := d.query(ctx, key, `SELECT id FROM chunks WHERE document_id IN (`+ph+`)`, anySlice(batch)...)
		if err != nil {
			return nil, nil, fmt.Errorf("chunks: %w", err)
		}
		for _, r := range res.Rows {
			erased[asStr(r[0])] = true
		}
	}
	return rows, erased, nil
}

// releaseEdgeProbe bounds how many chunk ids one statement read probes for.
const releaseEdgeProbe = 100

// releaseEdgesToRedact reads every recorded statement whose text names an erased
// chunk, as an end, an outside end or an evidence row's chunk, and returns those with
// something left to erase. Chunk ids are hex, so a LIKE on one matches it literally;
// each candidate is then parsed and checked exactly. The release of each one changed
// now, or carrying an erased mark from before, is added to touched.
func (d *Document) releaseEdgesToRedact(ctx context.Context, key sqlmem.ScopeKey, erased map[string]bool, touched map[string]bool) ([]pendingReleaseEdge, error) {
	ids := make([]string, 0, len(erased))
	for id := range erased {
		if id != "" && !strings.ContainsAny(id, `%_\`) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	seen := map[string]bool{}
	var out []pendingReleaseEdge
	for _, batch := range batchesOf(ids, releaseEdgeProbe) {
		var conds []string
		var args []any
		for _, id := range batch {
			conds = append(conds, `row_json LIKE ? OR evidence_json LIKE ? OR external_id = ?`)
			args = append(args, "%"+id+"%", "%"+id+"%", id)
		}
		if err := d.copyRows(ctx, key, `SELECT release_id, edge_id, row_json, evidence_json, coalesce(external_id, ''), coalesce(external_title, '')
			FROM document_release_edges WHERE `+strings.Join(conds, " OR "), "release_id, edge_id", args, func(_ []string, r []any) error {
			rel, edge := asStr(r[0]), asStr(r[1])
			if seen[rel+"\x00"+edge] {
				return nil
			}
			seen[rel+"\x00"+edge] = true
			row, ev, title, changed := erasedReleaseEdge(asStr(r[2]), asStr(r[3]), asStr(r[4]), asStr(r[5]), erased)
			if changed {
				out = append(out, pendingReleaseEdge{release: rel, edge: edge, row: row, evidence: ev, title: title})
				touched[rel] = true
			} else if strings.Contains(row, `"erased":true`) || strings.Contains(ev, `"erased":true`) || title == releaseErasedTitle {
				touched[rel] = true // redacted by an earlier run
			}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("document_release_edges: %w", err)
		}
	}
	return out, nil
}

// EraseSubjectsFromDocumentReleases redacts the bound subjects' documents from every
// document release of ctx's tenant scope and agent scopes (see the file comment); with
// dryRun it counts and writes nothing. A tenant with no such scope has nothing to
// redact, and nothing is provisioned to find out.
func (d *Document) EraseSubjectsFromDocumentReleases(ctx context.Context, subjects []SubjectBinding, dryRun bool) (DocumentReleaseErasure, error) {
	var out DocumentReleaseErasure
	var docIDs []string
	for _, s := range subjects {
		if s.DocumentID != "" {
			docIDs = append(docIDs, s.DocumentID)
		}
	}
	if len(docIDs) == 0 || d.SqlMem == nil {
		return out, nil
	}
	tenantKey, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return out, err
	}
	scopes, err := d.SqlMem.ListTenantScopes(ctx, tenantKey.Tenant)
	if err != nil {
		return out, err
	}
	var keys []sqlmem.ScopeKey
	for _, sk := range scopes {
		// The listing is the tenant's; the comparison is belt-and-braces.
		if sk.Tenant == tenantKey.Tenant && (sk.Scope == "tenant" || sk.Scope == "agent") {
			keys = append(keys, sqlmem.ScopeKey{Tenant: sk.Tenant, Scope: sk.Scope, ScopeID: sk.ScopeID})
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Scope != keys[j].Scope {
			return keys[i].Scope > keys[j].Scope // the tenant scope first
		}
		return keys[i].ScopeID < keys[j].ScopeID
	})
	for _, k := range keys {
		r, err := d.redactDocumentReleases(ctx, k, docIDs, dryRun)
		out.add(r)
		if err != nil {
			// Counted, not named: the error reaches the erasure's audit record.
			return out, fmt.Errorf("a %s scope's document releases: %w", k.Scope, err)
		}
	}
	return out, nil
}
