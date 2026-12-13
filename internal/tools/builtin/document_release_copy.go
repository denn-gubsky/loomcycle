package builtin

// document_release_copy.go — RFC IB P3: copy_documents from_release, the fork from a
// mark. Live documents are written, under new ids, from the rows a release recorded
// (document_release.go) rather than from the live scope, into to_scope at the
// recorded Path names rewritten by path_map.
//
// THE SAME COPY. Planning and writing follow copy_documents (document_copy.go) and
// share its pieces: the target-name checks (planTargetNames), the key-collision probe
// (targetKeyCollision), the row-to-insert builder (copyInsertFor), the demotion of a
// run's statements into the tenant scope (carriedAsProposal), the 500-document bound,
// dry_run by default, and the answer's shape (copyResult). The release's rows are read
// with P2's readers (readReleasedDocs, readRecordedStatements).
//
// WHAT DIFFERS (RFC IB §3.5, review point 8):
//
//   - Access: the release must be readable in full (readableRelease, §9.2) — the same
//     question a read of it asks. A release the caller cannot read in full is answered
//     as missing, whole. The target asks what copy_documents asks of it.
//   - A document the release holds redacted ([erased], §3.6) is refused as erased: its
//     text is gone, and a live [erased] document would pass a redaction off as
//     content. A statement that joins it, or quotes it, is left behind as dangling.
//   - is_subject and holds_facts depend on chunk_memory_meta, which a release does not
//     record. They are asked of the live scope by the recorded chunk ids: a chunk
//     still carrying fact metadata there refuses its document. A document purged
//     since is no longer known to be one, and is copied as plain chunks (the copy
//     never writes fact metadata, so it never mints a subject or a fact).
//   - Revisions and annotations are not carried; neither was recorded. Each chunk
//     starts at revision 1, with one history entry holding its recorded body, as a
//     chunk create_chunk writes. Derived units are not carried either (a release does
//     not record them); the bodies are embedded in the target as they are written.
//   - fields.copied_from on the root carries release_id beside scope and document_id.
//   - An imported document (its recorded root fields carry an import provenance) gets
//     the import origin on every body, so its text is never served as a remembered
//     fact; the live provenance records are not read.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// releaseCopyTables are the recorded tables a copy from a release writes, each with
// the columns whose ids it re-points. A recorded row of any other table fails its
// document (fail closed: a table a later census adds needs its remapping named here).
// Path names (releaseDirentTable) are not rows; they become the target names.
func releaseCopyTables(docRemap, chunkRemap func(any) any) map[string]map[string]func(any) any {
	return map[string]map[string]func(any) any{
		"documents":     {"id": docRemap, "root_chunk_id": chunkRemap},
		"chunks":        {"id": chunkRemap, "document_id": docRemap, "parent_id": chunkRemap},
		"chunk_types":   {"document_id": docRemap},
		"document_tags": {"document_id": docRemap},
		"chunk_tags":    {"chunk_id": chunkRemap},
		"chunk_layout":  {"chunk_id": chunkRemap},
		"chunk_assets":  {"chunk_id": chunkRemap},
	}
}

// releaseCopyTableOrder writes a document's tables parent first.
var releaseCopyTableOrder = []string{"documents", "chunks", "chunk_types", "document_tags", "chunk_tags", "chunk_layout", "chunk_assets"}

// fromReleaseCopy is the release side of a copy plan: what was recorded of each member.
type fromReleaseCopy struct {
	rel   DocumentRelease
	docs  map[string]*releasedDoc
	stmts []recordedStatement // carried, by plan.statements' order
}

// copyFromRelease is op=copy_documents with from_release.
func (d *Document) copyFromRelease(ctx context.Context, src sqlmem.ScopeKey, srcMem store.MemoryScope, dst sqlmem.ScopeKey, dstMem store.MemoryScope, in docInput, pathMap [][2]string) (tools.Result, error) {
	const op = "copy_documents"
	if in.UnderPath != "" || len(in.UnderPaths) > 0 {
		return errValidation(op+": from_release copies what the release recorded; under_path and under_paths name live documents",
			"Leave them out, or narrow the release with document_ids (ids it holds; op=release_snapshot lists them)."), nil
	}
	rel, refused, err := d.readableRelease(ctx, src, op, in.FromRelease)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}
	ids, err := d.releaseCopySet(ctx, src, rel.ID, in.DocumentIDs)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if len(ids) > copyMaxDocuments {
		return errValidation(fmt.Sprintf("%s: the set holds %d documents, at most %d per call", op, len(ids), copyMaxDocuments),
			"Split the set: pass document_ids (ids the release holds) in batches."), nil
	}
	docs, err := d.readReleasedDocs(ctx, src, rel.ID, ids)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	plan := &copyPlan{src: src, dst: dst, srcMem: srcMem, dstMem: dstMem, chunkDoc: map[string]string{},
		counts: map[string]int{}, chunkMap: map[string]string{}}
	rc := &fromReleaseCopy{rel: rel, docs: docs}
	if err := d.planReleaseCopy(ctx, plan, rc, op, ids, pathMap); err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if err := d.planReleaseStatements(ctx, plan, rc); err != nil {
		return errFrom(op+": statements: "+err.Error(), err), nil
	}
	dryRun := in.DryRun == nil || *in.DryRun
	if !dryRun {
		d.writeReleaseCopy(ctx, plan, rc)
	}
	out := copyResult(plan, dryRun)
	out["from_release"] = releaseRef(rel)
	return jsonResult(out)
}

// releaseCopySet is the call's set: document_ids in the order named, each once, or
// every document the release recorded, in id order.
func (d *Document) releaseCopySet(ctx context.Context, key sqlmem.ScopeKey, relID string, named []string) ([]string, error) {
	var ids []string
	if len(named) > 0 {
		seen := map[string]bool{}
		for _, id := range named {
			if id = strings.TrimSpace(id); id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		return ids, nil
	}
	err := d.copyRows(ctx, key, `SELECT document_id FROM document_release_rows WHERE release_id = ? AND table_name = 'documents'`,
		"document_id", []any{relID}, func(_ []string, r []any) error {
			ids = append(ids, asStr(r[0]))
			return nil
		})
	return ids, err
}

// planReleaseCopy checks every document of the set as planCopy does, against what the
// release recorded of it, and decides its target names.
func (d *Document) planReleaseCopy(ctx context.Context, p *copyPlan, rc *fromReleaseCopy, op string, ids []string, pathMap [][2]string) error {
	dstACL := d.newDocACL(ctx, p.dst)
	// FAILS CLOSED, as planCopy does. A take refuses the ontology's documents, but a
	// document may have become a scheme document since.
	ontology, err := d.ontologyDocSet(ctx, p.src)
	if err != nil {
		return fmt.Errorf("could not determine which documents are the tenant ontology's: %w", err)
	}
	subjects, facts, err := d.releasedFactDocs(ctx, p.src, rc.docs)
	if err != nil {
		return err
	}
	claimed := map[string]string{}
	for _, id := range ids {
		rd := rc.docs[id]
		if rd == nil {
			p.refuse(id, copyNotFound, "the release holds no document "+id)
			continue
		}
		doc := &copyDoc{id: id, title: asStr(rd.row["title"]), names: rd.paths}
		erased := rd.erased
		for _, c := range rd.chunks {
			erased = erased || c.erased
		}
		switch {
		case erased:
			p.refuse(id, copyErased, "the release holds this document redacted ("+releaseErasedTitle+"); its text is gone and is not copied")
			continue
		case id == ontology.main:
			p.refuse(id, copyIsOntology, "the tenant ontology is edited in place, never copied or moved")
			continue
		case ontology.isScheme(id):
			p.refuse(id, copyIsSchemeDocument, "a scheme document the tenant ontology references is part of it, "+
				"and is edited in place, never copied or moved")
			continue
		case subjects[id]:
			p.refuse(id, copyIsSubject, "a subject document is not copied between scopes")
			continue
		case facts[id]:
			p.refuse(id, copyHoldsFacts, "a document holding facts is not copied between scopes")
			continue
		}
		sourceNames := doc.names
		if len(sourceNames) == 0 {
			sourceNames = []string{"/documents/" + docDefaultPathSegment(doc.title, id)}
		}
		if ok, err := d.planTargetNames(ctx, p, op, dstACL, doc, sourceNames, pathMap, claimed); err != nil {
			return err
		} else if !ok {
			continue
		}
		if code, detail, err := d.releasedKeyCollision(ctx, p, dstACL, rd); err != nil {
			return err
		} else if code != "" {
			p.refuse(id, code, detail)
			continue
		}
		for _, t := range doc.targets {
			claimed[t] = id
		}
		for _, c := range rd.chunks {
			doc.chunks = append(doc.chunks, c.row.ID)
			p.chunkDoc[c.row.ID] = id
		}
		p.docs = append(p.docs, doc)
	}
	p.counts["documents"] = len(p.docs)
	chunks, assets := 0, 0
	for _, doc := range p.docs {
		chunks += len(doc.chunks)
		for _, r := range rc.docs[doc.id].raw {
			if r.table == "chunk_assets" {
				assets++
			}
		}
	}
	p.counts["chunks"], p.counts["assets"] = chunks, assets
	return nil
}

// releasedFactDocs answers is_subject and holds_facts for the recorded documents. A
// release does not record chunk_memory_meta, so the live scope is asked by the
// recorded chunk ids, soft-deleted rows included: a document whose recorded root still
// has a natural key there is a subject, one with any recorded chunk carrying fact
// metadata holds facts.
func (d *Document) releasedFactDocs(ctx context.Context, key sqlmem.ScopeKey, docs map[string]*releasedDoc) (subjects, facts map[string]bool, err error) {
	subjects, facts = map[string]bool{}, map[string]bool{}
	docOf, root := map[string]string{}, map[string]bool{}
	var ids []string
	for id, rd := range docs {
		root[asStr(rd.row["root_chunk_id"])] = true
		for _, c := range rd.chunks {
			docOf[c.row.ID] = id
			ids = append(ids, c.row.ID)
		}
	}
	sort.Strings(ids)
	for _, batch := range batchesOf(ids, copyBatch) {
		res, err := d.query(ctx, key, `SELECT chunk_id, coalesce(natural_key, ''), coalesce(deleted_natural_key, '') FROM chunk_memory_meta
			WHERE chunk_id IN (`+placeholders(len(batch))+`)`, anySlice(batch)...)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range res.Rows {
			c := asStr(r[0])
			facts[docOf[c]] = true
			if root[c] && (asStr(r[1]) != "" || asStr(r[2]) != "") {
				subjects[docOf[c]] = true
			}
		}
	}
	return subjects, facts, nil
}

// releasedKeyCollision is copyKeyCollision over the recorded chunk rows: a work key or
// identity key the target already holds refuses the document.
func (d *Document) releasedKeyCollision(ctx context.Context, p *copyPlan, dstACL *docACL, rd *releasedDoc) (string, string, error) {
	for _, col := range []string{"work_key", "identity_key"} {
		seen := map[string]bool{}
		var keys []string
		for _, r := range rd.raw {
			if r.table != "chunks" {
				continue
			}
			if k := asStr(r.row[col]); k != "" && !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		if code, detail, err := d.targetKeyCollision(ctx, p, dstACL, col, keys); err != nil || code != "" {
			return code, detail, err
		}
	}
	return "", "", nil
}

// planReleaseStatements sorts every recorded statement touching a member's chunks, as
// planStatements does: carried when both ends and every evidence chunk are members and
// nothing in it was erased, dangling otherwise. A dangling statement's far end is
// listed when it is a chunk of the release (readable, since the release is) or a live
// chunk in a document the caller may read; otherwise it is neither listed nor counted,
// as in a live copy.
func (d *Document) planReleaseStatements(ctx context.Context, p *copyPlan, rc *fromReleaseCopy) error {
	stmts, err := d.readRecordedStatements(ctx, p.src, rc.rel.ID, func(rs recordedStatement) bool {
		_, from := p.chunkDoc[rs.s.FromID]
		_, to := p.chunkDoc[rs.s.ToID]
		return from || to
	})
	if err != nil {
		return err
	}
	var far []string
	for _, rs := range stmts {
		for _, end := range []string{rs.s.FromID, rs.s.ToID} {
			if _, member := p.chunkDoc[end]; !member {
				far = append(far, end)
			}
		}
	}
	inRelease, err := d.releaseChunkDocs(ctx, p.src, rc.rel.ID, far)
	if err != nil {
		return err
	}
	outside := d.liveFarEndReadable(ctx, p.src)
	for _, rs := range stmts {
		_, fromIn := p.chunkDoc[rs.s.FromID]
		_, toIn := p.chunkDoc[rs.s.ToID]
		why := ""
		switch {
		case !fromIn:
			why = "from"
		case !toIn:
			why = "to"
		case rs.erased:
			why = "erased"
		}
		if why == "" {
			for _, e := range rs.evidence {
				if e.Quote == releaseErasedTitle {
					why = "erased"
					break
				}
				if _, member := p.chunkDoc[e.ChunkID]; e.ChunkID != "" && !member {
					why = "evidence"
				}
			}
		}
		if why == "" {
			p.statements = append(p.statements, rs.s.ID)
			rc.stmts = append(rc.stmts, rs)
			continue
		}
		farEnd := ""
		if why == "from" {
			farEnd = rs.s.FromID
		} else if why == "to" {
			farEnd = rs.s.ToID
		}
		if _, recorded := inRelease[farEnd]; farEnd != "" && !recorded {
			ok, err := outside(farEnd)
			if err != nil {
				return err
			}
			if !ok {
				p.hiddenDangling++
				continue
			}
		}
		p.danglingCount++
		if len(p.dangling) < copyMaxListed {
			p.dangling = append(p.dangling, map[string]any{"statement_id": rs.s.ID, "kind": rs.s.Kind, "from": rs.s.FromID, "to": rs.s.ToID, "outside": why})
		}
	}
	p.counts["statements"] = len(p.statements)
	return nil
}

// liveFarEndReadable asks, for a chunk outside the release, what a release read asks
// (RFC IB §9.3): it exists now in a document the caller may read.
func (d *Document) liveFarEndReadable(ctx context.Context, key sqlmem.ScopeKey) func(string) (bool, error) {
	acl := d.newDocACL(ctx, key)
	return func(chunkID string) (bool, error) {
		res, err := d.query(ctx, key, `SELECT document_id FROM chunks WHERE chunks.deleted_at IS NULL AND id = ?`, chunkID)
		if err != nil || len(res.Rows) == 0 {
			return false, err
		}
		return acl.permits(ctx, "read", asStr(res.Rows[0][0]))
	}
}

// writeReleaseCopy writes every member, then the statements between them, as writeCopy
// does.
func (d *Document) writeReleaseCopy(ctx context.Context, p *copyPlan, rc *fromReleaseCopy) {
	var done []*copyDoc
	for _, doc := range p.docs {
		bodies, err := d.writeReleasedDocumentRows(ctx, p, rc, doc)
		if err != nil {
			// The error goes back to the caller in the refusal's detail, not to the
			// log: it can quote row values.
			slog.WarnContext(ctx, "copy_documents from_release: rows of a document failed", "document_id", doc.id, "release_id", rc.rel.ID)
			p.refuse(doc.id, copyWriteFailed, err.Error())
			for _, c := range doc.chunks {
				delete(p.chunkMap, c)
			}
			continue
		}
		d.writeReleasedBodies(ctx, p, rc, doc, bodies)
		for _, t := range doc.targets {
			if _, err := d.registerDocDirent(ctx, p.dst, doc.newID, t); err != nil {
				p.nameFailures = append(p.nameFailures, map[string]any{"document_id": doc.newID, "path": t, "error": err.Error()})
			}
		}
		done = append(done, doc)
	}
	p.docs = done
	p.counts["documents"] = len(done)
	d.writeReleasedStatements(ctx, p, rc)
	for _, doc := range done {
		d.publishIngested(ctx, p.dst, p.dstMem, doc.newID, "copied", nil)
	}
}

// writeReleasedDocumentRows writes one document's recorded rows into the target in
// one transaction under new ids, each chunk at revision 1 with that revision's history
// row. It returns each source chunk's recorded body, read before the transaction.
func (d *Document) writeReleasedDocumentRows(ctx context.Context, p *copyPlan, rc *fromReleaseCopy, doc *copyDoc) (map[string]chunkBody, error) {
	rd := rc.docs[doc.id]
	doc.newID = newDocID()
	local := map[string]string{}
	for _, c := range doc.chunks {
		local[c] = newDocID()
	}
	tables := releaseCopyTables(
		func(v any) any { return remapID(v, map[string]string{doc.id: doc.newID}) },
		func(v any) any { return remapID(v, local) })
	// Every read happens before the target transaction opens: a SQLite scope has one
	// connection, and the release may be in the target scope.
	bodies := map[string]chunkBody{}
	byTable := map[string][]releasedRow{}
	for _, r := range rd.raw {
		if r.table == releaseDirentTable {
			continue
		}
		if _, known := tables[r.table]; !known {
			return nil, fmt.Errorf("the release records rows of %s, which a copy from a release does not write", r.table)
		}
		byTable[r.table] = append(byTable[r.table], r)
		if r.table == "chunks" {
			cb, err := d.releasedBody(ctx, p.src, r.bodySHA)
			if err != nil {
				return nil, fmt.Errorf("body of %s: %w", r.key, err)
			}
			bodies[r.key] = cb
		}
	}
	actor, now := tools.RunIdentity(ctx).UserID, time.Now().UnixNano()
	var inserts []copyInsert
	for _, table := range releaseCopyTableOrder {
		dstCols, err := d.tableColumns(ctx, p.dst, table)
		if err != nil {
			return nil, err
		}
		for _, r := range byTable[table] {
			row := r.row
			switch table {
			case "chunks":
				// Revisions are not carried (RFC IB §3.5): the copy starts at revision 1.
				row = withValue(row, "revision", int64(1))
			case "chunk_assets":
				_, data, ok := d.releasedAsset(ctx, p.src, r.assetSHA)
				if !ok {
					return nil, fmt.Errorf("the release holds no image bytes for %s", r.key)
				}
				row = withValue(row, "bytes", data)
			}
			ins, err := releasedInsert(copyTable{name: table, remap: tables[table]}, dstCols, row)
			if err != nil {
				return nil, err
			}
			inserts = append(inserts, ins)
		}
	}
	// Revision 1's history row, as create_chunk writes it, for each chunk with a body.
	for _, r := range byTable["chunks"] {
		if cb := bodies[r.key]; cb.Body != "" {
			inserts = append(inserts, copyInsert{
				stmt: `INSERT INTO chunk_revisions (chunk_id, revision, created_at, actor, body) VALUES (?, 1, ?, ?, ?)`,
				vals: []any{local[r.key], now, actor, cb.Body},
			})
		}
	}
	if err := d.withSqlTxn(ctx, p.dst, func(txnID string) error {
		return execInserts(ctx, d, txnID, inserts)
	}); err != nil {
		return nil, err
	}
	for k, v := range local {
		p.chunkMap[k] = v
	}
	return bodies, nil
}

// withValue is row with col set to v, row itself unchanged: the recorded row is P2's
// and may be read again.
func withValue(row map[string]any, col string, v any) map[string]any {
	out := make(map[string]any, len(row)+1)
	for k, x := range row {
		out[k] = x
	}
	out[col] = v
	return out
}

// writeReleasedBodies writes the recorded bodies of a member's chunks into the target
// and embeds them there. The root records where it was copied from.
func (d *Document) writeReleasedBodies(ctx context.Context, p *copyPlan, rc *fromReleaseCopy, doc *copyDoc, bodies map[string]chunkBody) {
	rd := rc.docs[doc.id]
	tenant := direntTenant(ctx)
	dstID := docMemScopeID(p.dstMem, p.dst)
	root := asStr(rd.row["root_chunk_id"])
	var prov store.MemoryProvenance
	if recordedImport(bodies[root].Fields) {
		prov.Origin = store.OriginImport
	}
	for _, c := range rd.chunks {
		cb, nc := bodies[c.row.ID], p.chunkMap[c.row.ID]
		if c.row.ID == root {
			cb.Fields = setJSONField(cb.Fields, "copied_from", map[string]any{"scope": p.src.Scope, "document_id": doc.id, "release_id": rc.rel.ID})
		} else if cb.Body == "" && len(cb.Fields) == 0 {
			continue // a chunk recorded with no body gets none
		}
		value, _ := json.Marshal(cb)
		newKey := chunkBodyKey(nc)
		var err error
		// Each body is filed under the NEW document, so the change feed places it.
		if prov.IsZero() {
			err = d.Store.MemorySet(store.WithChangeDocument(ctx, doc.newID), tenant, p.dstMem, dstID, newKey, value, 0)
		} else {
			err = d.Store.MemorySetProvenance(store.WithChangeDocument(ctx, doc.newID), tenant, p.dstMem, dstID, newKey, value, 0, prov)
		}
		if err != nil {
			p.bodyFailures++
			p.failDoc(doc.id, "a body could not be written")
			slog.WarnContext(ctx, "copy_documents from_release: write body", "chunk_id", nc, "err", err)
			continue
		}
		d.embedBody(ctx, tenant, p.dstMem, p.dst, newKey, nc, c.row.Type, cb.Body)
	}
}

// recordedImport reports whether a recorded root's fields carry an import's
// provenance with the import origin.
func recordedImport(fields json.RawMessage) bool {
	m, ok := fieldsObject(fields)
	if !ok || m[importProvenanceKey] == nil {
		return false
	}
	var p map[string]any
	if json.Unmarshal(m[importProvenanceKey], &p) != nil {
		return false
	}
	return p[importFieldOrigin] == store.OriginImport
}

// writeReleasedStatements writes the carried statements with their evidence under new
// ids, as copyStatements does, once every chunk they join exists in the target.
func (d *Document) writeReleasedStatements(ctx context.Context, p *copyPlan, rc *fromReleaseCopy) {
	edgeCols, err := d.tableColumns(ctx, p.dst, "chunk_edges")
	var evCols map[string]bool
	if err == nil {
		evCols, err = d.tableColumns(ctx, p.dst, "chunk_edge_evidence")
	}
	if err != nil {
		p.statementsFailed += len(rc.stmts)
		p.statementError = err.Error()
		p.counts["statements"] = 0
		return
	}
	written := 0
	for _, rs := range rc.stmts {
		from, to := rs.s.FromID, rs.s.ToID
		failEnds := func() {
			p.failDoc(p.chunkDoc[from], "a relation could not be written")
			p.failDoc(p.chunkDoc[to], "a relation could not be written")
		}
		if p.chunkMap[from] == "" || p.chunkMap[to] == "" {
			p.statementsFailed++
			failEnds()
			continue
		}
		newEdge := newDocID()
		edgeRemap := func(v any) any { return remapID(v, map[string]string{rs.s.ID: newEdge}) }
		chunkRemap := func(v any) any { return remapID(v, p.chunkMap) }
		demote := carriedAsProposal(ctx, p.dstMem, asStr(rs.row["method"]), asStr(rs.row["kind"]), asStr(rs.row["run_id"]))
		rows := []copyInsert{}
		ins, err := releasedInsert(copyTable{name: "chunk_edges", remap: map[string]func(any) any{"id": edgeRemap, "from_id": chunkRemap, "to_id": chunkRemap}}, edgeCols, rs.row)
		if err == nil {
			rows = append(rows, ins)
			for _, e := range rs.evidenceRows {
				var ev copyInsert
				ev, err = releasedInsert(copyTable{name: "chunk_edge_evidence", remap: map[string]func(any) any{
					"id": func(any) any { return newDocID() }, "edge_id": edgeRemap, "chunk_id": chunkRemap}}, evCols, e)
				if err != nil {
					break
				}
				rows = append(rows, ev)
			}
		}
		if err == nil {
			err = d.withSqlTxn(ctx, p.dst, func(txnID string) error {
				if err := execInserts(ctx, d, txnID, rows); err != nil || !demote {
					return err
				}
				// As copyStatements: the verdict and the ruling are judged afresh.
				return d.execTxn(ctx, txnID, `UPDATE chunk_edges SET status = ?, operator_ruled_at = NULL, ruled_by = NULL,
					judged_at = NULL, judge_reason = NULL, judged_by = NULL, verdict_confidence = NULL
					WHERE id = ? AND status = ?`, edgeStatusProposed, newEdge, edgeStatusAsserted)
			})
		}
		if err != nil {
			slog.WarnContext(ctx, "copy_documents from_release: statement failed", "statement_id", rs.s.ID)
			if p.statementError == "" {
				p.statementError = err.Error()
			}
			p.statementsFailed++
			failEnds()
			continue
		}
		written++
	}
	p.counts["statements"] = written
}

// releasedInsert is copyInsertFor over a decoded recorded row, its columns in name
// order.
func releasedInsert(t copyTable, dstCols map[string]bool, row map[string]any) (copyInsert, error) {
	cols := make([]string, 0, len(row))
	for c := range row {
		cols = append(cols, c)
	}
	sort.Strings(cols)
	vals := make([]any, len(cols))
	for i, c := range cols {
		vals[i] = row[c]
	}
	return copyInsertFor(t, dstCols, cols, vals)
}
