package builtin

// document_release_diff.go — RFC IB P2: release_diff compares a document release with
// another release of the same scope, or with the live set it recorded ("current").
// Shaped after the ontology's release diff (document_ontology_release_diff.go):
// documents, chunks and statements are matched by id, so a renamed chunk is one
// changed chunk, never a removal and an addition; a row an erasure redacted on either
// side is reported as erased and never compared, so its text is never shown.
//
// THE LIVE SIDE is the documents the release recorded and, for a release taken by
// under_path, the documents under that path now. It asks what a live read asks: a
// document the caller may not read now is not on it (reported removed, as a live read
// answers it missing), and its name and title are never shown.
//
// STATEMENTS on both sides answer the same question for an end outside that side's
// documents: the chunk must exist now in a document the caller may read, as
// graph_snapshot asks of an off-page end; otherwise the statement is left out of both
// sides alike, so it shows as no change rather than as one that names a hidden end.
//
// BOUNDED: the live side is refused past the operator's storage.document_releases.
// max_documents, the same bound a take has; the answer lists at most limit changes
// (default 500, at most 5000) and counts all of them.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	releaseDiffDefault = 500
	releaseDiffMax     = 5000
	releaseDiffCurrent = "current"
)

// releaseDiffChange is one document, chunk or statement that differs.
type releaseDiffChange struct {
	Kind       string `json:"kind"` // document | chunk | statement
	ID         string `json:"id"`
	DocumentID string `json:"document_id,omitempty"`
	// Change: added | removed | changed | erased for a document or chunk; added |
	// ended | changed | erased for a statement.
	Change string `json:"change"`
	// Title is releaseErasedTitle on an erased row, which carries nothing else.
	Title   string         `json:"title,omitempty"`
	Changed []string       `json:"changed,omitempty"`
	Before  map[string]any `json:"before,omitempty"`
	After   map[string]any `json:"after,omitempty"`
}

// releaseDiffSide is one side of a diff: its documents, the chunk → document map, its
// statements, and how to read one chunk's (body, fields) when the hashes differ.
type releaseDiffSide struct {
	docs     map[string]*releasedDoc
	chunkDoc map[string]string
	stmts    map[string]recordedStatement
	body     func(c releasedChunk) (chunkBody, error)
}

func (s *releaseDiffSide) index() {
	s.chunkDoc = map[string]string{}
	for id, doc := range s.docs {
		for _, c := range doc.chunks {
			s.chunkDoc[c.row.ID] = id
		}
	}
}

// releaseDiff is op=release_diff.
func (d *Document) releaseDiff(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	const op = "release_diff"
	if in.FromRelease == "" || in.ToRelease == "" {
		return errValidation(op+": missing required field: from_release and to_release (a release id, or \"current\" for the live set)",
			"List the releases with op=list_releases."), nil
	}
	limit := releaseDiffDefault
	if in.Limit > 0 {
		limit = min(in.Limit, releaseDiffMax)
	}
	from, refused, err := d.readableRelease(ctx, key, op, in.FromRelease)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}
	before, err := d.releasedDiffSide(ctx, key, from.ID)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	var after *releaseDiffSide
	var toInfo map[string]any
	if in.ToRelease == releaseDiffCurrent {
		var r *tools.Result
		if after, r, err = d.liveDiffSide(ctx, key, mscope, from); err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		} else if r != nil {
			return *r, nil
		}
		toInfo = map[string]any{"current": true}
	} else {
		to, refused, err := d.readableRelease(ctx, key, op, in.ToRelease)
		if err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
		if refused != nil {
			return *refused, nil
		}
		if after, err = d.releasedDiffSide(ctx, key, to.ID); err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
		toInfo = releaseDiffInfo(to)
	}
	outside := d.outsideChunkCheck(ctx, key)
	for _, side := range []*releaseDiffSide{before, after} {
		if err := side.keepAnswerableStatements(ctx, outside); err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
	}
	changes, err := diffReleaseSides(before, after)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	counts := map[string]map[string]int{"documents": {}, "chunks": {}, "statements": {}}
	for _, c := range changes {
		counts[c.Kind+"s"][c.Change]++
	}
	truncated := len(changes) > limit
	if truncated {
		changes = changes[:limit]
	}
	return jsonResult(map[string]any{"from": releaseDiffInfo(from), "to": toInfo, "changes": changes,
		"counts": counts, "truncated": truncated})
}

func releaseDiffInfo(rel DocumentRelease) map[string]any {
	out := map[string]any{"id": rel.ID, "name": rel.Name, "content_version": rel.ContentVersion, "created_at": rel.CreatedAt}
	if rel.Redacted {
		out["redacted"] = true
	}
	return out
}

// releasedDiffSide reads a whole release as a side.
func (d *Document) releasedDiffSide(ctx context.Context, key sqlmem.ScopeKey, relID string) (*releaseDiffSide, error) {
	docs, err := d.readReleasedDocs(ctx, key, relID, nil)
	if err != nil {
		return nil, err
	}
	side := &releaseDiffSide{docs: docs, stmts: map[string]recordedStatement{}}
	stmts, err := d.readRecordedStatements(ctx, key, relID, func(recordedStatement) bool { return true })
	if err != nil {
		return nil, err
	}
	for _, rs := range stmts {
		side.stmts[rs.s.ID] = rs
	}
	side.body = func(c releasedChunk) (chunkBody, error) { return d.releasedBody(ctx, key, c.bodySHA) }
	side.index()
	return side, nil
}

// liveDiffSide reads the live set a release recorded, as the caller may read it now.
func (d *Document) liveDiffSide(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, rel DocumentRelease) (*releaseDiffSide, *tools.Result, error) {
	var ids []string
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if err := d.copyRows(ctx, key, `SELECT document_id FROM document_release_rows WHERE release_id = ? AND table_name = 'documents'`,
		"document_id", []any{rel.ID}, func(_ []string, r []any) error { add(asStr(r[0])); return nil }); err != nil {
		return nil, nil, err
	}
	if rel.Selection.UnderPath != "" {
		under, err := d.documentsUnderPath(ctx, key, rel.Selection.UnderPath)
		if err != nil {
			return nil, nil, err
		}
		sort.Strings(under)
		for _, id := range under {
			add(id)
		}
	}
	// Counted before the caller's rules are asked, so the refusal gives no number: it
	// would count documents the caller may not read.
	if limit := d.releaseLimits().Documents(); len(ids) > limit {
		r := errBusiness(fmt.Sprintf("release_diff: the live set holds more documents than the operator's limit of %d a release may hold (storage.document_releases.max_documents)", limit),
			"Take a release of the live set and diff the two releases, or ask an operator to raise the limit.")
		return nil, &r, nil
	}
	acl := d.newDocACL(ctx, key)
	side := &releaseDiffSide{docs: map[string]*releasedDoc{}, stmts: map[string]recordedStatement{}}
	for _, batch := range batchesOf(ids, copyBatch) {
		res, err := d.query(ctx, key, `SELECT id, title, root_chunk_id, type, status FROM documents
			WHERE documents.deleted_at IS NULL AND `+notMoving+` AND id IN (`+placeholders(len(batch))+`)`, anySlice(batch)...)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range res.Rows {
			id := asStr(r[0])
			if acl != nil {
				if ok, err := acl.readable(ctx, id); err != nil {
					return nil, nil, err
				} else if !ok {
					continue
				}
			}
			side.docs[id] = &releasedDoc{id: id, row: map[string]any{"title": asStr(r[1]), "root_chunk_id": asStr(r[2]),
				"type": asStr(r[3]), "status": asStr(r[4])}}
		}
	}
	live := make([]string, 0, len(side.docs))
	for id := range side.docs {
		live = append(live, id)
	}
	sort.Strings(live)
	names, err := d.namesOfDocuments(ctx, key, live)
	if err != nil {
		return nil, nil, err
	}
	withheld := questionWithholdingOf(ctx)
	chunkTags := map[string][]string{}
	for _, batch := range batchesOf(live, copyBatch) {
		ph, args := placeholders(len(batch)), anySlice(batch)
		if err := d.copyRows(ctx, key, `SELECT document_id, tag FROM document_tags WHERE document_id IN (`+ph+`)`, "document_id, tag", args,
			func(_ []string, r []any) error {
				doc := side.docs[asStr(r[0])]
				doc.tags = append(doc.tags, asStr(r[1]))
				return nil
			}); err != nil {
			return nil, nil, err
		}
		if err := d.copyRows(ctx, key, `SELECT `+chunkSelectCols+` FROM chunks WHERE chunks.deleted_at IS NULL AND document_id IN (`+ph+`)`, "id", args,
			func(cols []string, r []any) error {
				row := scanChunkRow(cols, r)
				if !withheld.withholds(row.ID) {
					side.docs[row.DocumentID].chunks = append(side.docs[row.DocumentID].chunks, releasedChunk{row: row})
				}
				return nil
			}); err != nil {
			return nil, nil, err
		}
		if err := d.copyRows(ctx, key, `SELECT chunk_id, tag FROM chunk_tags WHERE chunk_id IN (SELECT id FROM chunks WHERE chunks.deleted_at IS NULL AND document_id IN (`+ph+`))`,
			"chunk_id, tag", args, func(_ []string, r []any) error {
				chunkTags[asStr(r[0])] = append(chunkTags[asStr(r[0])], asStr(r[1]))
				return nil
			}); err != nil {
			return nil, nil, err
		}
	}
	assetSHA := map[string]string{}
	var chunkIDs []string
	for _, id := range live {
		doc := side.docs[id]
		doc.paths = append([]string{}, names[id]...)
		sort.Strings(doc.paths)
		sort.Strings(doc.tags)
		for _, c := range doc.chunks {
			chunkIDs = append(chunkIDs, c.row.ID)
		}
	}
	for _, batch := range batchesOf(chunkIDs, copyBatch) {
		// Hashed as a take hashes them, so an unchanged image is no change.
		if err := d.copyRows(ctx, key, `SELECT chunk_id, media_type, bytes FROM chunk_assets WHERE chunk_id IN (`+placeholders(len(batch))+`)`,
			"chunk_id", anySlice(batch), func(_ []string, r []any) error {
				sum := sha256.Sum256(append([]byte(asStr(r[1])+"\x00"), asBytes(r[2])...))
				assetSHA[asStr(r[0])] = hex.EncodeToString(sum[:])
				return nil
			}); err != nil {
			return nil, nil, err
		}
	}
	// Bodies after every row is read: a SQLite scope has one connection.
	for _, id := range live {
		doc := side.docs[id]
		for i := range doc.chunks {
			c := &doc.chunks[i]
			b, err := d.readBody(ctx, mscope, key, c.row.ID)
			if err != nil {
				return nil, nil, fmt.Errorf("read the body of %s: %w", c.row.ID, err)
			}
			c.bodySHA = releaseBodySHA(b.Body, string(b.Fields))
			c.tags = chunkTags[c.row.ID]
			sort.Strings(c.tags)
			c.assetSHA = assetSHA[c.row.ID]
		}
	}
	side.index()
	stmts, err := d.liveStatementsTouching(ctx, key, chunkIDs)
	if err != nil {
		return nil, nil, err
	}
	for _, rs := range stmts {
		side.stmts[rs.s.ID] = rs
	}
	side.body = func(c releasedChunk) (chunkBody, error) { return d.readBody(ctx, mscope, key, c.row.ID) }
	return side, nil, nil
}

// liveStatementsTouching reads every statement with an end in chunks, as a take
// records them (all of them, whatever their status), with their evidence.
func (d *Document) liveStatementsTouching(ctx context.Context, key sqlmem.ScopeKey, chunks []string) ([]recordedStatement, error) {
	rows := map[string]statementRow{}
	for _, batch := range batchesOf(chunks, copyBatch) {
		ph := placeholders(len(batch))
		args := append(anySlice(batch), anySlice(batch)...)
		if err := d.copyRows(ctx, key, `SELECT `+statementCols+` FROM chunk_edges e WHERE e.from_id IN (`+ph+`) OR e.to_id IN (`+ph+`)`, "e.id", args,
			func(_ []string, r []any) error {
				s := scanStatement(r)
				rows[s.ID] = s
				return nil
			}); err != nil {
			return nil, err
		}
	}
	ids := make([]string, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]recordedStatement, 0, len(ids))
	ev := map[string][]edgeEvidenceRow{}
	for _, batch := range batchesOf(ids, copyBatch) {
		got, _, err := d.evidenceFor(ctx, key, batch, 0)
		if err != nil {
			return nil, err
		}
		for k, v := range got {
			ev[k] = v
		}
	}
	for _, id := range ids {
		out = append(out, recordedStatement{s: rows[id], evidence: ev[id]})
	}
	return out, nil
}

// outsideChunkCheck answers, once per chunk, whether a chunk outside a side's
// documents may be shown: it exists now, is not a withheld question, and lies in a
// document the caller may read.
func (d *Document) outsideChunkCheck(ctx context.Context, key sqlmem.ScopeKey) func(id string) (bool, error) {
	known := map[string]bool{}
	withheld := questionWithholdingOf(ctx)
	return func(id string) (bool, error) {
		if ok, seen := known[id]; seen {
			return ok, nil
		}
		ok := false
		if !withheld.withholds(id) {
			var err error
			if ok, err = d.chunkReadable(ctx, key, id); err != nil {
				return false, err
			}
		}
		known[id] = ok
		return ok, nil
	}
}

// keepAnswerableStatements drops each statement with an end the caller may not be
// shown (outside the side's documents and not answerable live), and each evidence
// row quoting such a chunk.
func (s *releaseDiffSide) keepAnswerableStatements(ctx context.Context, outside func(string) (bool, error)) error {
	shown := func(id string) (bool, error) {
		if _, in := s.chunkDoc[id]; in {
			return !questionWithholdingOf(ctx).withholds(id), nil
		}
		return outside(id)
	}
	for id, rs := range s.stmts {
		keep := true
		for _, end := range []string{rs.s.FromID, rs.s.ToID} {
			ok, err := shown(end)
			if err != nil {
				return err
			}
			keep = keep && ok
		}
		if !keep {
			delete(s.stmts, id)
			continue
		}
		kept := rs.evidence[:0]
		for _, e := range rs.evidence {
			if e.ChunkID != "" {
				ok, err := shown(e.ChunkID)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
			}
			kept = append(kept, e)
		}
		rs.evidence = kept
		s.stmts[id] = rs
	}
	return nil
}

// diffReleaseSides lists every document, chunk and statement that differs, ordered by
// kind (documents, chunks, statements), then document, then id.
func diffReleaseSides(before, after *releaseDiffSide) ([]releaseDiffChange, error) {
	var out []releaseDiffChange
	erased := func(kind, id, doc string) {
		out = append(out, releaseDiffChange{Kind: kind, ID: id, DocumentID: doc, Change: "erased", Title: releaseErasedTitle})
	}
	for _, id := range unionKeys(before.docs, after.docs) {
		b, a := before.docs[id], after.docs[id]
		switch {
		case (b != nil && b.erased) || (a != nil && a.erased):
			if b == nil || a == nil || !b.erased || !a.erased {
				erased("document", id, id)
			}
		case b == nil:
			out = append(out, releaseDiffChange{Kind: "document", ID: id, DocumentID: id, Change: "added", After: docDiffState(a)})
		case a == nil:
			out = append(out, releaseDiffChange{Kind: "document", ID: id, DocumentID: id, Change: "removed", Before: docDiffState(b)})
		default:
			bs, as := docDiffState(b), docDiffState(a)
			if changed := changedKeys(bs, as, "title", "type", "status", "tags", "paths"); len(changed) > 0 {
				out = append(out, releaseDiffChange{Kind: "document", ID: id, DocumentID: id, Change: "changed", Changed: changed, Before: bs, After: as})
			}
		}
	}
	bc, ac := before.chunks(), after.chunks()
	for _, id := range unionKeys(bc, ac) {
		b, a := bc[id], ac[id]
		doc := ""
		if a != nil {
			doc = a.row.DocumentID
		} else {
			doc = b.row.DocumentID
		}
		switch {
		case (b != nil && b.erased) || (a != nil && a.erased):
			if b == nil || a == nil || !b.erased || !a.erased {
				erased("chunk", id, doc)
			}
		case b == nil:
			out = append(out, releaseDiffChange{Kind: "chunk", ID: id, DocumentID: doc, Change: "added", After: chunkDiffState(*a)})
		case a == nil:
			out = append(out, releaseDiffChange{Kind: "chunk", ID: id, DocumentID: doc, Change: "removed", Before: chunkDiffState(*b)})
		default:
			bs, as := chunkDiffState(*b), chunkDiffState(*a)
			var changed []string
			if b.row.DocumentID != a.row.DocumentID || b.row.ParentID != a.row.ParentID || b.row.Position != a.row.Position {
				changed = append(changed, "moved")
			}
			changed = append(changed, changedKeys(bs, as, "title", "type", "status", "tags")...)
			if !sameInt64Ptr(b.row.ValidAt, a.row.ValidAt) || !sameInt64Ptr(b.row.InvalidAt, a.row.InvalidAt) {
				changed = append(changed, "validity")
			}
			if b.bodySHA != a.bodySHA {
				bb, err := before.body(*b)
				if err != nil {
					return nil, err
				}
				ab, err := after.body(*a)
				if err != nil {
					return nil, err
				}
				if bb.Body != ab.Body {
					changed = append(changed, "body")
				}
				if !bytes.Equal(bb.Fields, ab.Fields) {
					changed = append(changed, "fields")
				}
			}
			if b.assetSHA != a.assetSHA {
				changed = append(changed, "asset")
			}
			if len(changed) > 0 {
				out = append(out, releaseDiffChange{Kind: "chunk", ID: id, DocumentID: doc, Change: "changed", Changed: changed, Before: bs, After: as})
			}
		}
	}
	for _, id := range unionKeys(before.stmts, after.stmts) {
		b, bok := before.stmts[id]
		a, aok := after.stmts[id]
		doc := before.chunkDoc[b.s.FromID]
		if aok {
			doc = after.chunkDoc[a.s.FromID]
			if doc == "" {
				doc = after.chunkDoc[a.s.ToID]
			}
		} else if doc == "" {
			doc = before.chunkDoc[b.s.ToID]
		}
		switch {
		case (bok && b.erased) || (aok && a.erased):
			if !bok || !aok || !b.erased || !a.erased {
				erased("statement", id, doc)
			}
		case !bok:
			out = append(out, releaseDiffChange{Kind: "statement", ID: id, DocumentID: doc, Change: "added", After: statementDiffState(a)})
		case !aok:
			out = append(out, releaseDiffChange{Kind: "statement", ID: id, DocumentID: doc, Change: "ended", Before: statementDiffState(b)})
		default:
			bs, as := statementDiffState(b), statementDiffState(a)
			changed := changedKeys(bs, as, "status", "confidence", "valid_at", "invalid_at", "expired_at", "method", "attributes", "evidence")
			if len(changed) == 0 {
				continue
			}
			change := "changed"
			if (a.s.ExpiredAt != nil && b.s.ExpiredAt == nil) || (a.s.Status == edgeStatusRejected && b.s.Status != edgeStatusRejected) {
				change = "ended"
			}
			out = append(out, releaseDiffChange{Kind: "statement", ID: id, DocumentID: doc, Change: change, Changed: changed, Before: bs, After: as})
		}
	}
	order := map[string]int{"document": 0, "chunk": 1, "statement": 2}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return order[out[i].Kind] < order[out[j].Kind]
		}
		if out[i].DocumentID != out[j].DocumentID {
			return out[i].DocumentID < out[j].DocumentID
		}
		return out[i].ID < out[j].ID
	})
	if out == nil {
		out = []releaseDiffChange{}
	}
	return out, nil
}

// chunks maps every chunk of the side by id.
func (s *releaseDiffSide) chunks() map[string]*releasedChunk {
	out := map[string]*releasedChunk{}
	for _, doc := range s.docs {
		for i := range doc.chunks {
			out[doc.chunks[i].row.ID] = &doc.chunks[i]
		}
	}
	return out
}

func docDiffState(doc *releasedDoc) map[string]any {
	return map[string]any{"title": asStr(doc.row["title"]), "type": asStr(doc.row["type"]), "status": asStr(doc.row["status"]),
		"tags": nonNilStrings(doc.tags), "paths": nonNilStrings(doc.paths)}
}

func chunkDiffState(c releasedChunk) map[string]any {
	return map[string]any{"title": c.row.Title, "type": c.row.Type, "status": c.row.Status, "parent_id": c.row.ParentID,
		"position": c.row.Position, "tags": nonNilStrings(c.tags), "valid_at": c.row.ValidAt, "invalid_at": c.row.InvalidAt}
}

func statementDiffState(rs recordedStatement) map[string]any {
	s := rs.s
	quotes := make([]map[string]any, 0, len(rs.evidence))
	for _, e := range rs.evidence {
		quotes = append(quotes, map[string]any{"chunk_id": e.ChunkID, "quote": e.Quote, "stale": e.Stale, "part": e.Part})
	}
	attrs := ""
	if len(s.Attributes) > 0 {
		b, _ := json.Marshal(s.Attributes)
		attrs = string(b)
	}
	return map[string]any{"from_id": s.FromID, "to_id": s.ToID, "kind": s.Kind, "status": s.Status, "confidence": s.Confidence,
		"valid_at": s.ValidAt, "invalid_at": s.InvalidAt, "expired_at": s.ExpiredAt, "method": s.Method,
		"attributes": attrs, "evidence": quotes}
}

// changedKeys names the keys whose values differ, compared as JSON.
func changedKeys(before, after map[string]any, keys ...string) []string {
	var out []string
	for _, k := range keys {
		b, _ := json.Marshal(before[k])
		a, _ := json.Marshal(after[k])
		if !bytes.Equal(a, b) {
			out = append(out, k)
		}
	}
	return out
}

func sameInt64Ptr(a, b *int64) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// unionKeys is the sorted union of two maps' keys.
func unionKeys[V any](a, b map[string]V) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range []map[string]V{a, b} {
		for k := range m {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	sort.Strings(out)
	return out
}
