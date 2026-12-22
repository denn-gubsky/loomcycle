package builtin

// document_release_read.go — RFC IB P2: reading a document release. release_snapshot
// answers in graph_snapshot's shape, the release argument on get_chunk, get_document
// and export_md answers one chunk, one document or its Markdown as recorded, and
// release_diff (document_release_diff.go) compares a release with another or with the
// live set. Every read writes nothing.
//
// EACH READ ANSWERS AS ITS LIVE OP DID AT THE TAKE. A release's rows are the SELECT *
// rows the live ops read, so each read lays them out with the live op's own code
// (renderChunkTreeFrom, exportEdgeLine, snapshotDocumentSection, snapshotChunkSection)
// and the live op's statement visibility (recordedStatementVisible). What a release
// does not record is not shown: fact metadata, the 3D map, annotations, renders, and
// anything derived from the live scope (definitional, boilerplate, memberships).
//
// ACCESS (RFC IB §3.4, Q4). A read of a release asks what a read of each document it
// holds asks of the live document, at every Path name the release recorded for it
// (releaseReadable; the bare scope for a document recorded with none, as a redacted
// one is). As get_release does, a release the caller may not read IN FULL is answered
// as missing, whole: a snapshot or a diff that dropped its unreadable documents would
// describe a state the release does not hold, and listing what it left out would name
// what is hidden. What lies outside the release — the far end of a statement leaving
// the set, an evidence quote from another document — is asked of the live scope, as
// the live op asks it.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// releaseReadOps take `release`: each reads one chunk, one document or its Markdown as
// a release recorded it.
var releaseReadOps = map[string]bool{"get_chunk": true, "get_document": true, "export_md": true}

// releaseArgRefusal refuses release arguments where they would be ignored, and the
// additions to a release read that read the live scope.
func releaseArgRefusal(in docInput) *tools.Result {
	fail := func(msg, fix string) *tools.Result {
		r := errValidation(in.Op+": "+msg, fix)
		return &r
	}
	if in.Release != "" {
		if !releaseReadOps[in.Op] {
			return fail("release is taken by get_chunk, get_document and export_md only",
				"Read a release with those ops, release_snapshot or release_diff, or leave release out.")
		}
		if in.WithSummary || in.WithMemberships || in.Across {
			return fail("with_summary, with_memberships and across_scopes read the live scope, so they do not go with release",
				"Leave them out, or read the live document without release.")
		}
	}
	if in.ToRelease != "" && in.Op != "release_diff" {
		return fail("to_release is release_diff's", "Leave it out.")
	}
	if in.FromRelease != "" && in.Op != "release_diff" && in.Op != "copy_documents" {
		return fail("from_release is taken by release_diff and copy_documents only", "Leave it out.")
	}
	return nil
}

// releaseRef names the release a read answered from.
func releaseRef(rel DocumentRelease) map[string]any {
	return map[string]any{"id": rel.ID, "name": rel.Name, "created_at": rel.CreatedAt}
}

// decodeReleaseRow decodes a recorded row. A whole number is read as int64, never
// float64: a nanosecond instant does not survive a float64.
func decodeReleaseRow(raw string) map[string]any {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil || m == nil {
		return map[string]any{}
	}
	for k, v := range m {
		n, ok := v.(json.Number)
		if !ok {
			continue
		}
		if i, err := n.Int64(); err == nil {
			m[k] = i
		} else if f, err := n.Float64(); err == nil {
			m[k] = f
		}
	}
	return m
}

// releasedChunkRow is a recorded chunks row as the live reads scan one.
func releasedChunkRow(m map[string]any) chunkRow {
	cols := make([]string, 0, len(m))
	vals := make([]any, 0, len(m))
	for k, v := range m {
		cols = append(cols, k)
		vals = append(vals, v)
	}
	return scanChunkRow(cols, vals)
}

// releasedDoc is one document as a release recorded it.
type releasedDoc struct {
	id     string
	row    map[string]any // its documents row; nil when the release holds none
	erased bool
	tags   []string // sorted, as listDocumentTags returns them
	paths  []string // sorted
	chunks []releasedChunk
	// raw is every row recorded of the document, decoded, in the read's order: what a
	// copy from the release writes (document_release_copy.go).
	raw []releasedRow
}

// releasedRow is one recorded row as written: its table, key, decoded SELECT * row,
// and the hashes of its body and image.
type releasedRow struct {
	table, key        string
	row               map[string]any
	bodySHA, assetSHA string
}

// releasedChunk is one chunk as a release recorded it.
type releasedChunk struct {
	row      chunkRow
	erased   bool
	bodySHA  string
	updated  int64
	tags     []string       // sorted, as listChunkTags returns them
	asset    map[string]any // its chunk_assets row without the bytes; nil for none
	assetSHA string
}

// readReleasedDocs reads what release relID recorded of docIDs (every document of it
// when nil). Each document's chunks come in (position, id) order, the order the live
// tree reads siblings in.
func (d *Document) readReleasedDocs(ctx context.Context, key sqlmem.ScopeKey, relID string, docIDs []string) (map[string]*releasedDoc, error) {
	out := map[string]*releasedDoc{}
	chunkTags := map[string][]string{}
	type asset struct {
		row map[string]any
		sha string
	}
	assets := map[string]asset{}
	read := func(where string, args []any) error {
		return d.copyRows(ctx, key, `SELECT document_id, table_name, row_key, row_json, coalesce(body_sha, ''), coalesce(asset_sha, '')
			FROM document_release_rows WHERE release_id = ?`+where, "document_id, table_name, row_key", append([]any{relID}, args...),
			func(_ []string, r []any) error {
				docID := asStr(r[0])
				doc := out[docID]
				if doc == nil {
					doc = &releasedDoc{id: docID}
					out[docID] = doc
				}
				table, m := asStr(r[1]), decodeReleaseRow(asStr(r[3]))
				doc.raw = append(doc.raw, releasedRow{table: table, key: asStr(r[2]), row: m, bodySHA: asStr(r[4]), assetSHA: asStr(r[5])})
				switch table {
				case "documents":
					doc.row = m
					doc.erased = doc.row["erased"] == true
				case "chunks":
					c := releasedChunk{row: releasedChunkRow(m), bodySHA: asStr(r[4])}
					c.erased = m["erased"] == true || c.bodySHA == releaseErasedSHA
					c.updated, _ = asInt64(m["updated_at"])
					doc.chunks = append(doc.chunks, c)
				case "document_tags":
					doc.tags = append(doc.tags, asStr(m["tag"]))
				case "chunk_tags":
					chunkTags[asStr(m["chunk_id"])] = append(chunkTags[asStr(m["chunk_id"])], asStr(m["tag"]))
				case "chunk_assets":
					assets[asStr(r[2])] = asset{row: m, sha: asStr(r[5])}
				case releaseDirentTable:
					doc.paths = append(doc.paths, asStr(r[2]))
				}
				return nil
			})
	}
	if docIDs == nil {
		if err := read("", nil); err != nil {
			return nil, err
		}
	} else {
		for _, batch := range batchesOf(docIDs, copyBatch) {
			if err := read(` AND document_id IN (`+placeholders(len(batch))+`)`, anySlice(batch)); err != nil {
				return nil, err
			}
		}
	}
	for id, doc := range out {
		if doc.row == nil {
			delete(out, id)
			continue
		}
		sort.Strings(doc.tags)
		sort.Strings(doc.paths)
		for i := range doc.chunks {
			c := &doc.chunks[i]
			c.tags = chunkTags[c.row.ID]
			sort.Strings(c.tags)
			if a, ok := assets[c.row.ID]; ok {
				c.asset, c.assetSHA = a.row, a.sha
			}
		}
		sort.Slice(doc.chunks, func(i, j int) bool {
			a, b := doc.chunks[i].row, doc.chunks[j].row
			if a.Position != b.Position {
				return a.Position < b.Position
			}
			return a.ID < b.ID
		})
	}
	return out, nil
}

// releasedBody reads a recorded (body, fields) by its hash. A redacted chunk's mark
// reads as an empty body.
func (d *Document) releasedBody(ctx context.Context, key sqlmem.ScopeKey, sha string) (chunkBody, error) {
	if sha == "" || sha == releaseErasedSHA {
		return chunkBody{}, nil
	}
	res, err := d.query(ctx, key, `SELECT body, fields FROM document_release_bodies WHERE sha = ?`, sha)
	if err != nil {
		return chunkBody{}, err
	}
	if len(res.Rows) == 0 {
		return chunkBody{}, fmt.Errorf("the release holds no body %s", sha)
	}
	cb := chunkBody{Body: asStr(res.Rows[0][0])}
	if f := asStr(res.Rows[0][1]); f != "" {
		cb.Fields = json.RawMessage(f)
	}
	return cb, nil
}

// releasedAsset reads a recorded image's bytes by their hash.
func (d *Document) releasedAsset(ctx context.Context, key sqlmem.ScopeKey, sha string) (string, []byte, bool) {
	if sha == "" {
		return "", nil, false
	}
	res, err := d.query(ctx, key, `SELECT media_type, bytes FROM document_release_assets WHERE sha = ?`, sha)
	if err != nil || len(res.Rows) == 0 {
		return "", nil, false
	}
	return asStr(res.Rows[0][0]), asBytes(res.Rows[0][1]), true
}

// releaseChunkDocs maps each of ids the release recorded as a chunk to its document.
func (d *Document) releaseChunkDocs(ctx context.Context, key sqlmem.ScopeKey, relID string, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, batch := range batchesOf(ids, copyBatch) {
		res, err := d.query(ctx, key, `SELECT row_key, document_id FROM document_release_rows
			WHERE release_id = ? AND table_name = 'chunks' AND row_key IN (`+placeholders(len(batch))+`)`, append([]any{relID}, anySlice(batch)...)...)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			out[asStr(r[0])] = asStr(r[1])
		}
	}
	return out, nil
}

// readableRelease is releaseByInput for a release read named by its id.
func (d *Document) readableRelease(ctx context.Context, key sqlmem.ScopeKey, op, id string) (DocumentRelease, *tools.Result, error) {
	return d.releaseByInput(ctx, key, op, docInput{ID: id})
}

// releasedDocID is the document a release read names: id or document_id, or path,
// a Path name the release recorded (not the live tree's).
func (d *Document) releasedDocID(ctx context.Context, key sqlmem.ScopeKey, op string, rel DocumentRelease, in docInput) (string, *tools.Result, error) {
	fail := func(r tools.Result) (string, *tools.Result, error) { return "", &r, nil }
	switch {
	case in.ID != "" && in.DocumentID != "" && in.ID != in.DocumentID:
		return fail(errValidation(fmt.Sprintf("%s: id %q and document_id %q name different documents; pass one", op, in.ID, in.DocumentID), ""))
	case in.ID != "":
		return in.ID, nil, nil
	case in.DocumentID != "":
		return in.DocumentID, nil, nil
	case in.Path == "":
		return fail(errValidation(op+": missing required field: document_id (or id, or path)",
			"Pass the document's id, or a path the release recorded; op=release_snapshot lists both."))
	}
	canonical, err := normalizePath(in.Path)
	if err != nil {
		return fail(errValidation(op+": path: "+err.Error(), docPathFix))
	}
	res, err := d.query(ctx, key, `SELECT document_id FROM document_release_rows WHERE release_id = ? AND table_name = ? AND row_key = ? LIMIT 1`,
		rel.ID, releaseDirentTable, canonical)
	if err != nil {
		return "", nil, err
	}
	if len(res.Rows) == 0 {
		return fail(errNotFound(op+": the release recorded no document at "+canonical, "List what it holds with op=release_snapshot."))
	}
	return asStr(res.Rows[0][0]), nil, nil
}

// releasedDocument reads one recorded document a release read names.
func (d *Document) releasedDocument(ctx context.Context, key sqlmem.ScopeKey, op string, in docInput) (DocumentRelease, *releasedDoc, *tools.Result, error) {
	rel, refused, err := d.readableRelease(ctx, key, op, in.Release)
	if err != nil || refused != nil {
		return rel, nil, refused, err
	}
	docID, refused, err := d.releasedDocID(ctx, key, op, rel, in)
	if err != nil || refused != nil {
		return rel, nil, refused, err
	}
	docs, err := d.readReleasedDocs(ctx, key, rel.ID, []string{docID})
	if err != nil {
		return rel, nil, nil, err
	}
	doc := docs[docID]
	if doc == nil {
		r := errNotFound(op+": the release holds no document "+docID, "List what it holds with op=release_snapshot.")
		return rel, nil, &r, nil
	}
	return rel, doc, nil, nil
}

// getReleasedChunk is get_chunk with release: the chunk as recorded, with its tags
// and its image's metadata.
func (d *Document) getReleasedChunk(ctx context.Context, key sqlmem.ScopeKey, in docInput) (tools.Result, error) {
	const op = "get_chunk"
	if in.ID == "" {
		return errValidation(op+": missing required field: id", "Pass `id`, a chunk id the release holds."), nil
	}
	rel, refused, err := d.readableRelease(ctx, key, op, in.Release)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}
	held, err := d.releaseChunkDocs(ctx, key, rel.ID, []string{in.ID})
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	missing := errNotFound(op+": the release holds no chunk "+in.ID, "List what it holds with op=release_snapshot.")
	docID, ok := held[in.ID]
	if !ok || questionWithholdingOf(ctx).withholds(in.ID) {
		return missing, nil
	}
	docs, err := d.readReleasedDocs(ctx, key, rel.ID, []string{docID})
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	doc := docs[docID]
	if doc == nil {
		return missing, nil
	}
	for _, c := range doc.chunks {
		if c.row.ID != in.ID {
			continue
		}
		cb, err := d.releasedBody(ctx, key, c.bodySHA)
		if err != nil {
			return errFrom(op+": body: "+err.Error(), err), nil
		}
		resp := chunkResponse(c.row, cb)
		if len(c.tags) > 0 {
			resp["tags"] = c.tags
		}
		if c.asset != nil {
			asset := map[string]any{"media_type": c.asset["media_type"], "size": c.asset["size"]}
			if g := releasedAssetGenerated(c.asset); g != nil {
				asset["generated"] = g
			}
			resp["asset"] = asset
		}
		if c.erased {
			resp["erased"] = true
		}
		resp["release"] = releaseRef(rel)
		return jsonResult(resp)
	}
	return missing, nil
}

// getReleasedDocument is get_document with release: the document's recorded row, tags
// and Path names, and its colour from its recorded root.
func (d *Document) getReleasedDocument(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	const op = "get_document"
	rel, doc, refused, err := d.releasedDocument(ctx, key, op, in)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}
	root := asStr(doc.row["root_chunk_id"])
	resp := map[string]any{"document_id": doc.id, "title": asStr(doc.row["title"]), "root_chunk_id": root,
		"paths": append([]string{}, doc.paths...), "release": releaseRef(rel)}
	if t := asStr(doc.row["type"]); t != "" {
		resp["type"] = t
	}
	if s := asStr(doc.row["status"]); s != "" {
		resp["status"] = s
	}
	if len(doc.tags) > 0 {
		resp["tags"] = doc.tags
	}
	if doc.erased {
		resp["erased"] = true
	}
	for _, c := range doc.chunks {
		if c.row.ID != root || root == "" {
			continue
		}
		// Colour is decoration, as in the live get_document: a read fault is no scheme.
		rootBody, _ := d.releasedBody(ctx, key, c.bodySHA)
		enabled, scheme := docColorMeta(rootBody)
		resp["color_enabled"] = enabled
		if len(scheme) > 0 && wantsColorScheme(ctx, in) {
			resp["color_scheme"] = scheme
		}
		if p := d.importedProvenance(ctx, mscope, key, root, rootBody); p != nil {
			resp["provenance"] = p
		}
	}
	return jsonResult(resp)
}

// releasedTreeSource reads a recorded document's tree for export_md: bodies and images
// from the release. A clean export expands an embed whose target is a chunk the
// release recorded, by id; an embed by name or Path is left as written, since
// resolving it would read the live tree.
func (d *Document) releasedTreeSource(ctx context.Context, key sqlmem.ScopeKey, relID string, doc *releasedDoc) chunkTreeSource {
	bodySHA := map[string]string{}
	assetSHA := map[string]string{}
	for _, c := range doc.chunks {
		bodySHA[c.row.ID] = c.bodySHA
		assetSHA[c.row.ID] = c.assetSHA
	}
	// recorded is the body hash of any chunk the release holds, this document's or
	// another's (an embed's target).
	recorded := func(id string) (string, bool) {
		if sha, ok := bodySHA[id]; ok {
			return sha, true
		}
		res, err := d.query(ctx, key, `SELECT coalesce(body_sha, '') FROM document_release_rows WHERE release_id = ? AND table_name = 'chunks' AND row_key = ? LIMIT 1`, relID, id)
		if err != nil || len(res.Rows) == 0 {
			return "", false
		}
		bodySHA[id] = asStr(res.Rows[0][0])
		return bodySHA[id], true
	}
	src := chunkTreeSource{
		body: func(id string) (chunkBody, error) {
			sha, ok := recorded(id)
			if !ok {
				return chunkBody{}, fmt.Errorf("the release holds no chunk %s", id)
			}
			return d.releasedBody(ctx, key, sha)
		},
		asset: func(id string) (string, []byte, bool) { return d.releasedAsset(ctx, key, assetSHA[id]) },
	}
	var expand func(body string, chain []string) string
	expand = func(body string, chain []string) string {
		matches := embedRe.FindAllStringSubmatchIndex(body, -1)
		if len(matches) == 0 {
			return body
		}
		var b strings.Builder
		last := 0
		for _, m := range matches {
			b.WriteString(body[last:m[0]])
			last = m[1]
			token, target := body[m[0]:m[1]], strings.TrimSpace(body[m[2]:m[3]])
			_, held := recorded(target)
			if !held || inChain(chain, target) || len(chain) > maxEmbedDepth || questionWithholdingOf(ctx).withholds(target) {
				b.WriteString(token)
				continue
			}
			cb, err := src.body(target)
			if err != nil {
				b.WriteString(token) // a store fault degrades gracefully, as live
				continue
			}
			b.WriteString(expand(cb.Body, append(chain, target)))
		}
		b.WriteString(body[last:])
		return b.String()
	}
	src.expand = func(body, chunkID string) string { return expand(body, []string{chunkID}) }
	return src
}

// exportReleasedMD is export_md with release: the document as export_md rendered it
// when the release was taken.
func (d *Document) exportReleasedMD(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	const op = "export_md"
	if in.render != nil || in.styleRead != nil || in.checkout != nil {
		return errValidation(op+": a release is exported as Markdown only", "Leave release out to render or check out the live document."), nil
	}
	rel, doc, refused, err := d.releasedDocument(ctx, key, op, in)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}
	// As loadChunkTree: the top-level chunks and every other one under its parent, each
	// slice in position order, the withheld questions left out.
	withheld := questionWithholdingOf(ctx)
	byParent := map[string][]chunkRow{}
	var roots []chunkRow
	for _, c := range doc.chunks {
		if withheld.withholds(c.row.ID) {
			continue
		}
		if c.row.ParentID == "" {
			roots = append(roots, c.row)
		} else {
			byParent[c.row.ParentID] = append(byParent[c.row.ParentID], c.row)
		}
	}
	includeMeta := in.IncludeMetadata == nil || *in.IncludeMetadata
	src := d.releasedTreeSource(ctx, key, rel.ID, doc)
	var prov map[string]any
	if len(roots) > 0 {
		rootBody, rerr := src.body(roots[0].ID)
		if rerr != nil {
			return errFrom(op+": body: "+rerr.Error(), rerr), nil
		}
		prov = d.importedProvenance(ctx, mscope, key, roots[0].ID, rootBody)
	}
	var b strings.Builder
	if err := renderChunkTreeFrom(src, &b, roots, byParent, 0, includeMeta); err != nil {
		return errFrom(op+": body: "+err.Error(), err), nil
	}
	if line := provenanceLine(prov); line != "" && !includeMeta {
		md := b.String()
		head, rest, _ := strings.Cut(md, "\n")
		b.Reset()
		b.WriteString(head + "\n\n" + line + "\n" + rest)
	}
	if includeMeta {
		lines, err := d.releasedEdgeLines(ctx, key, rel.ID, doc)
		if err != nil {
			return errFrom(op+": edges: "+err.Error(), err), nil
		}
		if len(lines) > 0 {
			b.WriteString("<!-- loom-edges:\n" + strings.Join(lines, "\n") + "\n-->\n")
		}
	}
	out := map[string]any{"markdown": b.String(), "document_id": doc.id, "title": asStr(doc.row["title"]), "release": releaseRef(rel)}
	if prov != nil {
		out["provenance"] = prov
	}
	return jsonResult(out)
}

// recordedStatement is one statement a release recorded.
type recordedStatement struct {
	s        statementRow
	evidence []edgeEvidenceRow
	erased   bool
	// row and evidenceRows are the decoded SELECT * rows as recorded, which a copy
	// from the release writes back (document_release_copy.go).
	row          map[string]any
	evidenceRows []map[string]any
}

// statementColNames are statementCols' column names, in its order, so a recorded row
// scans as a live one does.
var statementColNames = func() []string {
	var out []string
	for _, c := range strings.Split(statementCols, ",") {
		out = append(out, strings.TrimPrefix(strings.TrimSpace(c), "e."))
	}
	return out
}()

// decodeRecordedStatement reads a recorded statement row and its evidence rows.
func decodeRecordedStatement(rowJSON, evidenceJSON string) recordedStatement {
	m := decodeReleaseRow(rowJSON)
	vals := make([]any, statementColCount)
	for i, c := range statementColNames {
		if i < statementColCount {
			vals[i] = m[c]
		}
	}
	rs := recordedStatement{s: scanStatement(vals), erased: m["erased"] == true, row: m}
	var items []json.RawMessage
	_ = json.Unmarshal([]byte(evidenceJSON), &items)
	for _, it := range items {
		e := decodeReleaseRow(string(it))
		rs.evidenceRows = append(rs.evidenceRows, e)
		ev := edgeEvidenceRow{ID: asStr(e["id"]), ChunkID: asStr(e["chunk_id"]), SessionID: asStr(e["session_id"]),
			EventSeq: asInt64Ptr(e["event_seq"]), Scope: asStr(e["ref_scope"]), NaturalKey: asStr(e["ref_natural_key"]),
			Quote: asStr(e["quote"]), CharStart: asInt64Ptr(e["char_start"]), CharEnd: asInt64Ptr(e["char_end"]),
			Stale: asInt(e["stale"]) == 1, Part: asStr(e["part"])}
		ev.CreatedAt, _ = asInt64(e["created_at"])
		rs.evidence = append(rs.evidence, ev)
	}
	// evidenceFor's order.
	sort.SliceStable(rs.evidence, func(i, j int) bool {
		if rs.evidence[i].CreatedAt != rs.evidence[j].CreatedAt {
			return rs.evidence[i].CreatedAt < rs.evidence[j].CreatedAt
		}
		return rs.evidence[i].ID < rs.evidence[j].ID
	})
	return rs
}

// recordedStatementVisible asks a recorded statement what statementVisibility's clause
// asks a live one (refuted and retired ones out, no as_of): a release shows what its
// live op showed. A redacted statement has no status, and reads as asserted.
func recordedStatementVisible(s statementRow, includeProposed bool) bool {
	switch {
	case s.Status == edgeStatusProposed && !includeProposed:
		return false
	case s.Status == edgeStatusRejected:
		return false
	case s.VerdictConfidence != nil && *s.VerdictConfidence < withholdBelowConfidence:
		return false
	case s.ExpiredAt != nil:
		return false
	}
	return true
}

// readRecordedStatements reads release relID's statements that keep returns true for,
// in id order.
func (d *Document) readRecordedStatements(ctx context.Context, key sqlmem.ScopeKey, relID string, keep func(recordedStatement) bool) ([]recordedStatement, error) {
	var out []recordedStatement
	err := d.copyRows(ctx, key, `SELECT edge_id, row_json, evidence_json FROM document_release_edges WHERE release_id = ?`, "edge_id", []any{relID},
		func(_ []string, r []any) error {
			rs := decodeRecordedStatement(asStr(r[1]), asStr(r[2]))
			if keep(rs) {
				out = append(out, rs)
			}
			return nil
		})
	return out, err
}

// readableRecordedEvidence leaves out, as withholdUnreadableEvidence does live, each
// evidence row quoting a chunk the caller may not read: a chunk the release holds is
// readable (the release is), any other is asked of the live scope.
func (d *Document) readableRecordedEvidence(ctx context.Context, key sqlmem.ScopeKey, relID string, stmts []recordedStatement) error {
	if limits, err := d.newDocACL(ctx, key).limitsReading(ctx); err != nil || !limits {
		return err
	}
	var ids []string
	for _, rs := range stmts {
		for _, e := range rs.evidence {
			if e.ChunkID != "" {
				ids = append(ids, e.ChunkID)
			}
		}
	}
	held, err := d.releaseChunkDocs(ctx, key, relID, ids)
	if err != nil {
		return err
	}
	readable := map[string]bool{}
	for i := range stmts {
		kept := stmts[i].evidence[:0]
		for _, e := range stmts[i].evidence {
			ok := true
			if _, in := held[e.ChunkID]; e.ChunkID != "" && !in {
				seen := false
				if ok, seen = readable[e.ChunkID]; !seen {
					if ok, err = d.chunkReadable(ctx, key, e.ChunkID); err != nil {
						return err
					}
					readable[e.ChunkID] = ok
				}
			}
			if ok {
				kept = append(kept, e)
			}
		}
		stmts[i].evidence = kept
	}
	return nil
}

// releasedEdgeLines is exportEdgeLines over a release: the recorded statements leaving
// the document's chunks, proposed ones included, in the live trailer's order. The
// live trailer's inbound lines (a subject's fact naming this document by natural key)
// are not written: a release does not record fact metadata.
func (d *Document) releasedEdgeLines(ctx context.Context, key sqlmem.ScopeKey, relID string, doc *releasedDoc) ([]string, error) {
	mine := map[string]bool{}
	for _, c := range doc.chunks {
		mine[c.row.ID] = true
	}
	withheld := questionWithholdingOf(ctx)
	stmts, err := d.readRecordedStatements(ctx, key, relID, func(rs recordedStatement) bool {
		return mine[rs.s.FromID] && recordedStatementVisible(rs.s, true) && !withheld.withholds(rs.s.FromID) && !withheld.withholds(rs.s.ToID)
	})
	if err != nil {
		return nil, err
	}
	if err := d.readableRecordedEvidence(ctx, key, relID, stmts); err != nil {
		return nil, err
	}
	sort.Slice(stmts, func(i, j int) bool {
		a, b := stmts[i].s, stmts[j].s
		if a.FromID != b.FromID {
			return a.FromID < b.FromID
		}
		if a.ToID != b.ToID {
			return a.ToID < b.ToID
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.ID < b.ID
	})
	lines := make([]string, 0, len(stmts))
	for _, rs := range stmts {
		lines = append(lines, exportEdgeLine(rs.s.FromID, rs.s, rs.evidence))
	}
	return lines, nil
}

// releaseSnapshotSections are the graph_snapshot sections a release records.
var releaseSnapshotSections = []string{"documents", "chunks", "edges", "dirents"}

// releaseSnapshot is op=release_snapshot: graph_snapshot's answer read from a release,
// paged by whole documents in id order with graph_snapshot's cursor.
func (d *Document) releaseSnapshot(ctx context.Context, key sqlmem.ScopeKey, in docInput) (tools.Result, error) {
	const op = "release_snapshot"
	if len(in.DocumentIDs) > 0 || len(in.ChunkIDs) > 0 || in.Type != "" || len(in.Types) > 0 || in.Status != "" ||
		len(in.Statuses) > 0 || in.Tag != "" || in.TagPrefix != "" || in.AsOf != nil {
		return errValidation(op+": a release is read whole; it takes no document filter (document_ids, chunk_ids, type(s), status(es), tag, tag_prefix, as_of)",
			"Page through it with page_documents and after, or read one document with export_md and release."), nil
	}
	if len(in.Include) == 0 {
		in.Include = releaseSnapshotSections
	}
	for _, s := range in.Include {
		if s == "facts" || s == "projection" || s == "renders" {
			return errValidation(fmt.Sprintf("%s: a release does not record %s", op, s),
				"Pass include as any of: "+strings.Join(releaseSnapshotSections, ", ")+"."), nil
		}
	}
	req, refused := parseSnapshotRequest(op, in)
	if refused != nil {
		return *refused, nil
	}
	rel, refused, err := d.releaseByInput(ctx, key, op, in)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if refused != nil {
		return *refused, nil
	}

	args := []any{rel.ID}
	after := ""
	if req.after != "" {
		after = " AND document_id > ?"
		args = append(args, req.after)
	}
	args = append(args, req.page+1)
	res, err := d.query(ctx, key, `SELECT document_id, row_json FROM document_release_rows
		WHERE release_id = ? AND table_name = 'documents'`+after+` ORDER BY document_id LIMIT ?`, args...)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	rows := res.Rows
	more := len(rows) > req.page
	if more {
		rows = rows[:req.page]
	}
	docs := make([]snapshotDoc, 0, len(rows))
	pageIDs := make([]string, 0, len(rows))
	for _, r := range rows {
		m := decodeReleaseRow(asStr(r[1]))
		doc := snapshotDoc{id: asStr(r[0]), title: asStr(m["title"]), root: asStr(m["root_chunk_id"]), typ: asStr(m["type"]), status: asStr(m["status"])}
		doc.createdAt, _ = asInt64(m["created_at"])
		doc.updatedAt, _ = asInt64(m["updated_at"])
		docs = append(docs, doc)
		pageIDs = append(pageIDs, doc.id)
	}
	recorded := map[string]*releasedDoc{}
	if len(pageIDs) > 0 {
		if recorded, err = d.readReleasedDocs(ctx, key, rel.ID, pageIDs); err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
	}

	page := map[string]any{"documents": len(docs)}
	if more && len(docs) > 0 {
		page["next_cursor"] = encodeSnapshotCursor(docs[len(docs)-1].id)
	}
	out := map[string]any{"release": rel, "page": page}
	docIdx := make(map[string]int, len(docs))
	for i, doc := range docs {
		docIdx[doc.id] = i
	}
	var codeTypes, codeStatuses, codeKinds, codeClasses, codeMethods snapshotCodes
	if req.include["documents"] {
		names := map[string][]string{}
		shaOf := map[string]string{}
		for id, doc := range recorded {
			names[id] = doc.paths
			for _, c := range doc.chunks {
				shaOf[c.row.ID] = c.bodySHA
			}
		}
		rootBody := func(id string) chunkBody {
			body, _ := d.releasedBody(ctx, key, shaOf[id])
			return body
		}
		out["documents"] = snapshotDocumentSection(docs, names, rootBody, &codeTypes, &codeStatuses, wantsColorScheme(ctx, in))
	}
	var chunkIdx map[string]int
	if req.include["chunks"] {
		withheld := questionWithholdingOf(ctx)
		var chunks []snapshotChunk
		for _, doc := range docs {
			rd := recorded[doc.id]
			if rd == nil {
				continue
			}
			for _, c := range rd.chunks {
				if withheld.withholds(c.row.ID) {
					continue
				}
				chunks = append(chunks, snapshotChunk{id: c.row.ID, docID: c.row.DocumentID, parentID: c.row.ParentID,
					position: c.row.Position, typ: c.row.Type, status: c.row.Status, title: c.row.Title,
					validAt: c.row.ValidAt, invalidAt: c.row.InvalidAt, updatedAt: c.updated})
			}
		}
		var sec map[string]any
		sec, chunkIdx = snapshotChunkSection(docs, chunks, docIdx, false, &codeTypes, &codeStatuses, &codeClasses)
		out["chunks"] = sec
	}
	if req.include["edges"] {
		sec, err := d.releasedSnapshotEdges(ctx, key, rel.ID, req, chunkIdx, &codeKinds, &codeStatuses, &codeMethods)
		if err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
		out["edges"] = sec
	}
	// The Path skeleton is the same on every page, so it rides the first one only.
	if req.include["dirents"] && req.after == "" {
		sec, err := d.releasedSnapshotDirents(ctx, key, rel, docIdx, req.include["documents"])
		if err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
		out["dirents"] = sec
	}
	out["codes"] = map[string]any{
		"types": codeTypes.values(), "statuses": codeStatuses.values(), "kinds": codeKinds.values(),
		"fact_classes": codeClasses.values(), "methods": codeMethods.values(),
	}
	return jsonResult(out)
}

// releasedSnapshotEdges is snapshotEdges over a release: the recorded statements with
// an end on the page, under the default visibility, in id order, up to the budget. An
// end off the page is an external entry; one the release holds carries its recorded
// document, any other is asked of the live scope as graph_snapshot asks it, and the
// statement is dropped when that chunk is gone or its document unreadable.
func (d *Document) releasedSnapshotEdges(ctx context.Context, key sqlmem.ScopeKey, relID string, req snapshotRequest, chunkIdx map[string]int, kinds, statuses, methods *snapshotCodes) (map[string]any, error) {
	ids := []string{}
	fromCol, toCol, kindCode := []int{}, []int{}, []int{}
	auto := []bool{}
	created := []int64{}
	statusCode, methodCode := []int{}, []int{}
	confidence := []*float64{}
	validAt, invalidAt := []*int64{}, []*int64{}
	external := []snapshotExternal{}
	extIdx := map[string]int{}
	truncated := false

	withheld := questionWithholdingOf(ctx)
	stmts, err := d.readRecordedStatements(ctx, key, relID, func(rs recordedStatement) bool {
		_, from := chunkIdx[rs.s.FromID]
		_, to := chunkIdx[rs.s.ToID]
		return (from || to) && recordedStatementVisible(rs.s, req.includeProposed) &&
			!withheld.withholds(rs.s.FromID) && !withheld.withholds(rs.s.ToID)
	})
	if err != nil {
		return nil, err
	}
	var off []string
	for _, rs := range stmts {
		for _, end := range []string{rs.s.FromID, rs.s.ToID} {
			if _, on := chunkIdx[end]; !on {
				off = append(off, end)
			}
		}
	}
	endDoc, err := d.releaseChunkDocs(ctx, key, relID, off)
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	var live []string
	for _, id := range off {
		if _, ok := endDoc[id]; ok {
			held[id] = true
		} else {
			live = append(live, id)
		}
	}
	for _, batch := range batchesOf(live, copyBatch) {
		res, err := d.query(ctx, key, `SELECT id, document_id FROM chunks WHERE chunks.deleted_at IS NULL AND id IN (`+placeholders(len(batch))+`)`, anySlice(batch)...)
		if err != nil {
			return nil, err
		}
		for _, r := range res.Rows {
			endDoc[asStr(r[0])] = asStr(r[1])
		}
	}
	acl := d.newDocACL(ctx, key)
	limited, err := acl.limitsReading(ctx)
	if err != nil {
		return nil, err
	}
	readable := map[string]bool{}
	for _, rs := range stmts {
		keep := true
		for _, end := range []string{rs.s.FromID, rs.s.ToID} {
			if _, on := chunkIdx[end]; on || held[end] {
				continue
			}
			doc := endDoc[end]
			if doc == "" {
				keep = false // the chunk is gone: nowhere to place this end
				break
			}
			ok, seen := readable[doc]
			if !seen {
				ok = true
				if limited {
					if ok, err = acl.readable(ctx, doc); err != nil {
						return nil, err
					}
				}
				readable[doc] = ok
			}
			if !ok {
				keep = false
				break
			}
		}
		if !keep {
			continue
		}
		if len(ids) == req.edgeBudget {
			truncated = true
			break
		}
		var idx [2]int
		for j, end := range []string{rs.s.FromID, rs.s.ToID} {
			if i, on := chunkIdx[end]; on {
				idx[j] = i
				continue
			}
			i, seen := extIdx[end]
			if !seen {
				i = -(len(external) + 1)
				extIdx[end] = i
				external = append(external, snapshotExternal{Idx: i, ID: end, DocumentID: endDoc[end]})
			}
			idx[j] = i
		}
		ids = append(ids, rs.s.ID)
		fromCol = append(fromCol, idx[0])
		toCol = append(toCol, idx[1])
		kindCode = append(kindCode, kinds.code(rs.s.Kind))
		auto = append(auto, rs.s.Auto)
		statusCode = append(statusCode, statuses.code(rs.s.Status))
		methodCode = append(methodCode, methods.code(rs.s.Method))
		confidence = append(confidence, rs.s.Confidence)
		validAt = append(validAt, rs.s.ValidAt)
		invalidAt = append(invalidAt, rs.s.InvalidAt)
		created = append(created, rs.s.CreatedAt)
	}
	return map[string]any{
		"ids": ids, "from_idx": fromCol, "to_idx": toCol, "kind_code": kindCode, "auto": auto,
		"created_at": created, "status_code": statusCode, "method_code": methodCode, "confidence": confidence,
		"valid_at": validAt, "invalid_at": invalidAt, "external": external, "truncated": truncated,
	}, nil
}

// releasedSnapshotDirents is snapshotDirents over a release: the Path names it
// recorded at or under its root, and the directories leading to them below the root.
// A release records no directory of its own, so an empty one is never shown.
func (d *Document) releasedSnapshotDirents(ctx context.Context, key sqlmem.ScopeKey, rel DocumentRelease, docIdx map[string]int, withDocuments bool) (map[string]any, error) {
	prefix := "/"
	if rel.RootPath != "/" {
		prefix = dirPrefix(rel.RootPath)
	}
	type entry struct{ kind, docID string }
	entries := map[string]entry{}
	err := d.copyRows(ctx, key, `SELECT document_id, row_key FROM document_release_rows WHERE release_id = ? AND table_name = ?`,
		"row_key", []any{rel.ID, releaseDirentTable}, func(_ []string, r []any) error {
			full := asStr(r[1])
			if !strings.HasPrefix(full, prefix) {
				return nil
			}
			entries[full] = entry{kind: "document", docID: asStr(r[0])}
			for p := full[:strings.LastIndex(full, "/")+1]; len(p) > len(prefix) && strings.HasPrefix(p, prefix); {
				dir := strings.TrimSuffix(p, "/")
				if _, seen := entries[dir]; !seen {
					entries[dir] = entry{kind: "directory"}
				}
				p = dir[:strings.LastIndex(dir, "/")+1]
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for p := range entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	kinds, idx, docIDs := make([]string, len(paths)), make([]int, len(paths)), make([]string, len(paths))
	for i, p := range paths {
		e := entries[p]
		kinds[i], docIDs[i], idx[i] = e.kind, e.docID, -1
		if j, on := docIdx[e.docID]; on && withDocuments && e.kind == "document" {
			idx[i] = j
		}
	}
	return map[string]any{"paths": paths, "kinds": kinds, "document_idx": idx, "document_ids": docIDs}, nil
}
