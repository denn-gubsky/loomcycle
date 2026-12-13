package builtin

// document_index_text.go — THE text a document chunk is indexed under.
//
// Every path that writes or judges a chunk's embed text goes through chunkIndexText:
// the write path (embedBody), the admin backfill, the admin re-embed, and the stale-
// embedding purge. They used to compose the text separately, and drifted: re-embed
// indexed the raw JSON envelope, and both admin paths dropped an image's generated
// description. A rule that decides what search can FIND has to be one rule — a purge
// judging "indexable" differently from the writer deletes rows the writer re-creates,
// and a re-embed deriving a different text silently changes what a scope returns.
//
// WHAT CHANGED WITH IT: the text now carries a HEADER naming where the chunk sits —
//
//	<document title> — <heading path of the chunk>
//	<content>
//
// A section's text often never names its document or even its own topic ("we use the
// same setting as above"), so a question about one document retrieved another's chunk.
// Measured before adopting it (pre-registered, 911 Natural Questions over 911
// Wikipedia pages): R@5 0.912 → 0.935, p=0.0046. The header is DERIVED from the chunk
// tree at index time and never stored, so it cannot go stale in storage — only in the
// index, which the rename/move re-index keeps current.
//
// Readers never see it: bodies, get_chunk, export_md and search results are unchanged.

import (
	"context"
	"log/slog"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/lanegate"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// indexHeaderSep separates the document title from the heading path, and
// indexPathSep the headings within it.
const (
	indexHeaderSep = " — "
	indexPathSep   = " > "
	// chunkLineageMaxDepth bounds the walk to the root. A document is a tree, so the walk
	// ends at the root long before this; the bound only stops a corrupted parent cycle
	// from looping the query.
	chunkLineageMaxDepth = 64
)

// chunkLineage returns the titles from the document root down to the chunk (root first,
// the chunk itself last) and the chunk's stored type. ok is false when the chunk does
// not exist or the read failed — the caller indexes nothing rather than guessing.
func (d *Document) chunkLineage(ctx context.Context, key sqlmem.ScopeKey, chunkID string) (titles []string, chunkType string, ok bool) {
	if d.SqlMem == nil {
		return nil, "", false
	}
	res, err := d.query(ctx, key, `
		WITH RECURSIVE lineage(id, parent_id, title, type, depth) AS (
			SELECT id, parent_id, title, type, 0 FROM chunks WHERE chunks.deleted_at IS NULL AND id = ?
			UNION ALL
			SELECT c.id, c.parent_id, c.title, c.type, l.depth + 1
			  FROM chunks c JOIN lineage l ON c.id = l.parent_id
			 WHERE c.deleted_at IS NULL AND l.depth < ?
		)
		SELECT title, type, depth FROM lineage ORDER BY depth DESC`, chunkID, chunkLineageMaxDepth)
	if err != nil || len(res.Rows) == 0 {
		return nil, "", false
	}
	titles = make([]string, 0, len(res.Rows))
	for _, r := range res.Rows {
		titles = append(titles, strings.TrimSpace(asStr(r[0])))
	}
	// The chunk itself is the LAST row (depth 0), so its type is there.
	return titles, asStr(res.Rows[len(res.Rows)-1][1]), true
}

// chunkContentText is the type-specific part of the index text — what embedBody
// derived before the header existed, unchanged:
//
//   - prose   → the body, minus Markdown scaffolding (indexableText)
//   - mermaid → extracted labels + diagram kind
//   - image   → title + caption + the generated description
//
// skip is true for a body that is entirely a NON-mermaid media form (a data-URL image on
// an untyped chunk). Such a chunk was never indexed — its searchable text is a generated
// description, not the payload — and a header must not change that.
func (d *Document) chunkContentText(ctx context.Context, key sqlmem.ScopeKey, chunkID, chunkType, title, body string) (content string, skip bool) {
	switch chunkType {
	case "image":
		return imageEmbedText(title, body, d.assetDescription(ctx, key, chunkID)), false
	case "mermaid":
		return mermaidEmbedText(body), false
	}
	if typ, _, _, src := classifyMediaBody(body); typ != "" {
		if typ != "mermaid" {
			return "", true
		}
		return mermaidEmbedText(src), false
	}
	return indexableText(body), false
}

// chunkIndexText is the ONE definition of the text a chunk is indexed under. It returns
// "" when the chunk must not be indexed at all.
//
// The rules, in order:
//
//   - A body that is a non-mermaid media payload is never indexed (see chunkContentText).
//   - A chunk with CONTENT is indexed as header + "\n" + content.
//   - A non-root chunk with no content is indexed under its header alone — but only when
//     its OWN heading is real language. This is the old title fallback, generalised: a
//     bodyless chunk is usually a heading, and a heading is a real answer to a search.
//     A chunk whose own title carries no letter is still not indexed; the header must not
//     turn it into a row that matches the document's name and nothing else.
//   - The document ROOT with no content is NOT indexed. It used to be indexed under its
//     title, and then it outranked every section for any query naming the document
//     (measured: rank 1 on every question), while carrying nothing to read. With headers
//     every section carries the title, so the document stays findable through them.
//
// When the chunk tree cannot be read (no SQL Memory, a body whose chunk row is gone, a
// failed read), the text falls back to the CONTENT alone — what the old rule produced
// without a title. That direction is deliberate: the stale-embedding purge deletes a
// vector whose text derives to "", so failing to "" on a read error would un-index real
// content.
//
// chunkType may be "" (the admin paths do not know it); it is then read from the store.
func (d *Document) chunkIndexText(ctx context.Context, key sqlmem.ScopeKey, chunkID, chunkType, body string) string {
	titles, storedType, ok := d.chunkLineage(ctx, key, chunkID)
	if !ok {
		content, skip := d.chunkContentText(ctx, key, chunkID, chunkType, "", body)
		if skip {
			return ""
		}
		return content
	}
	if chunkType == "" {
		chunkType = storedType
	}
	own := titles[len(titles)-1]
	content, skip := d.chunkContentText(ctx, key, chunkID, chunkType, own, body)
	if skip {
		return ""
	}
	header := indexHeader(titles)
	switch {
	case content != "" && header != "":
		return header + "\n" + content
	case content != "":
		return content
	case len(titles) == 1: // the bodyless root
		return ""
	case indexableText(own) == "": // a heading with no language in it
		return ""
	default:
		return header
	}
}

// indexHeader renders "<document title> — <heading path>" from the root-first titles.
// The root alone renders as just the document title. A part with no letter in it
// (an empty title, "---") is dropped rather than indexed, the same judgement
// indexableText applies to bodies; a header left with nothing is "".
func indexHeader(titles []string) string {
	if len(titles) == 0 {
		return ""
	}
	doc := indexableText(titles[0])
	var path []string
	for _, t := range titles[1:] {
		if t = indexableText(t); t != "" {
			path = append(path, t)
		}
	}
	switch {
	case doc != "" && len(path) > 0:
		return doc + indexHeaderSep + strings.Join(path, indexPathSep)
	case doc != "":
		return doc
	default:
		return strings.Join(path, indexPathSep)
	}
}

// ChunkIndexTextForRow is chunkIndexText for the admin paths, which see memory ROWS
// rather than chunks: the backfill, the re-embed and the stale-embedding purge.
//
// isChunk is false for any row that is not a document chunk body — the caller keeps its
// own rule for those. For a chunk body, text is exactly what the write path would index
// ("" = index nothing). It lives here so the ""→"default" SQL-tenant rule stays in this
// package: chunk bodies key on the RAW tenant while SQL Memory canonicalises it, and
// restating that at a call site is how the tenant axis drifts.
func ChunkIndexTextForRow(ctx context.Context, mgr *sqlmem.Manager, tenant string,
	mscope store.MemoryScope, scopeID string, row store.MemoryEntry) (text string, isChunk bool) {

	// No SQL Memory means no tree to read a header or a type from; the builders then
	// fall back to the content alone (see chunkIndexText's fail-safe note), so a nil
	// manager is handled there rather than by indexing nothing here. A derived search
	// unit is a Document row too: an admin re-embed that treated it as a plain row
	// would embed its JSON envelope.
	d := &Document{SqlMem: mgr}
	// The Memory scope id is not the SQL Memory one for tenant scope ("" against the
	// tenant), so the tree is found through the one mapping that knows both.
	key, ok := docScopeKeyFor(tenant, mscope, scopeID)
	if !ok {
		key = sqlmem.ScopeKey{Tenant: sqlScopeTenantValue(tenant), Scope: string(mscope), ScopeID: scopeID}
	}
	return d.rowIndexText(ctx, key, row)
}

// reindexSyncMax is the subtree size up to which a re-index runs inline, before the op
// returns. Renaming a leaf heading is the common case and is then consistent the moment
// the call returns; a large subtree (a renamed document root re-indexes EVERY chunk)
// runs in the background instead of holding the caller for the length of its embedding
// calls.
const reindexSyncMax = 32

// subtreeChunks returns the chunk and every descendant, with their stored types. A
// SQL Memory row cap can clip a very large subtree; the clipped chunks keep their old
// index text until the operator re-index pass, and the truncation is logged.
func (d *Document) subtreeChunks(ctx context.Context, key sqlmem.ScopeKey, chunkID string) (ids, types []string, err error) {
	res, err := d.query(ctx, key, `
		WITH RECURSIVE sub(id, type, depth) AS (
			SELECT id, type, 0 FROM chunks WHERE chunks.deleted_at IS NULL AND id = ?
			UNION ALL
			SELECT c.id, c.type, s.depth + 1
			  FROM chunks c JOIN sub s ON c.parent_id = s.id
			 WHERE c.deleted_at IS NULL AND s.depth < ?
		)
		SELECT id, type FROM sub`, chunkID, chunkLineageMaxDepth)
	if err != nil {
		return nil, nil, err
	}
	if res.Truncated {
		slog.WarnContext(ctx, "document: re-index of a subtree was clipped by the SQL Memory row cap; "+
			"the rest keep their old index text until POST /v1/_document/reindex runs", "chunk_id", chunkID, "rows", len(res.Rows))
	}
	for _, r := range res.Rows {
		ids = append(ids, asStr(r[0]))
		types = append(types, asStr(r[1]))
	}
	return ids, types, nil
}

// reindexSubtree brings the index text of a chunk and everything under it back in line
// with the tree. It runs after anything that changes a title ABOVE other chunks — a
// rename (a chunk's title is in its descendants' headers, and a root's title is in
// every chunk's) or a move (the heading path changes for the whole moved subtree).
// Best-effort like every embed: a failure leaves a chunk under its old text and never
// fails the op that triggered it.
//
// AT MOST ONE PASS PER DOCUMENT RUNS AT A TIME. Each pass reads the tree as it goes, so
// two overlapping passes could finish out of order and the older one leave a vector for
// a title that has since changed again; and every overlapping pass over a large document
// was a full re-embed of it, with nothing bounding how many ran. A request that arrives
// while a pass runs only records its chunk; the running pass re-indexes the recorded
// subtrees before it lets go, and repeats while more arrive. Its last round starts after
// the last request was recorded, so it reads the final tree and its writes are the last
// ones. Chunks already carrying their current text are skipped, which keeps that round
// cheap.
//
// With no pass running, a small subtree is still re-indexed inline and is current when
// the op returns. One that arrives while a pass runs is current when that pass ends.
//
// The coalescing is per Document value: the one tool instance serves every run and the
// HTTP/gRPC/MCP document routes, and the ad-hoc &Document{} values built elsewhere
// either carry no embedder or never rename or move a chunk, so they never get here.
func (d *Document) reindexSubtree(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID, chunkID string) {
	if d.Embedder == nil || d.Store == nil || d.SqlMem == nil {
		return
	}
	dk := reindexDocKey{tenant: direntTenant(ctx), key: key, docID: docID}
	d.reindexMu.Lock()
	if pending, running := d.reindexing[dk]; running {
		pending[chunkID] = struct{}{}
		d.reindexMu.Unlock()
		return
	}
	if d.reindexing == nil {
		d.reindexing = map[reindexDocKey]map[string]struct{}{}
	}
	d.reindexing[dk] = map[string]struct{}{}
	d.reindexMu.Unlock()

	// This call owns the document's entry until it releases it or hands it to the
	// background. A pass that panics while owning it must still give it up: an entry left
	// behind turns every later re-index of the document into a request recorded for a
	// pass that is gone, until restart. The flag (rather than a recover and re-panic)
	// keeps the original panic and its stack for whoever handles it upstream, and keeps
	// the defer from deleting an entry a NEW owner took after this one released it.
	owned := true
	defer func() {
		if owned {
			d.dropReindex(dk)
		}
	}()

	ids, types, err := d.subtreeChunks(ctx, key, chunkID)
	if err != nil {
		slog.WarnContext(ctx, "document: re-index of a subtree failed", "chunk_id", chunkID, "err", err)
		ids, types = nil, nil
	}
	if len(ids) <= reindexSyncMax {
		d.reindexChunks(ctx, key, mscope, ids, types)
		if d.releaseReindex(dk) {
			owned = false
			return
		}
		// Requests arrived while this ran; their subtrees go to the background rather
		// than holding this caller for work it did not ask for.
		ids, types = nil, nil
	}
	// Detached from the caller's cancellation (the op has returned) but keeping its
	// values — the run identity and tenant the store keys on.
	//
	// It is also no longer anybody's request: the embeddings it makes queue in
	// the embedder's lane as background work, behind the calls of live runs.
	bg := lanegate.WithBackground(context.WithoutCancel(ctx))
	d.reindexJobs.Add(1)
	owned = false // the goroutine owns the entry from here
	go func() {
		defer d.reindexJobs.Done()
		// Nothing above this goroutine would recover a panic in it, and an unrecovered
		// panic in any goroutine ends the process. A failed pass is best-effort work like
		// every embed: log it, give up the document's entry, keep serving.
		defer func() {
			if r := recover(); r != nil {
				d.dropReindex(dk)
				slog.ErrorContext(bg, "document: re-index of a document panicked", "document_id", dk.docID, "panic", r)
			}
		}()
		d.reindexChunks(bg, key, mscope, ids, types)
		for {
			pending := d.takePendingReindex(dk)
			if pending == nil {
				return
			}
			for id := range pending {
				ids, types, err := d.subtreeChunks(bg, key, id)
				if err != nil {
					slog.WarnContext(bg, "document: re-index of a subtree failed", "chunk_id", id, "err", err)
					continue
				}
				d.reindexChunks(bg, key, mscope, ids, types)
			}
		}
	}()
}

// reindexDocKey names one document for the re-index coalescing. The raw tenant is part
// of it because the body rows key on it, while the SQL scope key canonicalises it.
type reindexDocKey struct {
	tenant string
	key    sqlmem.ScopeKey
	docID  string
}

// releaseReindex ends the document's pass if nothing was asked for while it ran, and
// reports whether it did. When it reports false the caller still owns the pass.
func (d *Document) releaseReindex(dk reindexDocKey) bool {
	d.reindexMu.Lock()
	defer d.reindexMu.Unlock()
	if len(d.reindexing[dk]) > 0 {
		return false
	}
	delete(d.reindexing, dk)
	return true
}

// dropReindex gives up the document's entry after a pass that panicked. The chunks
// recorded for it are dropped too; they keep their old index text until the next rename
// or move re-indexes them, or the operator re-index pass runs.
func (d *Document) dropReindex(dk reindexDocKey) {
	d.reindexMu.Lock()
	defer d.reindexMu.Unlock()
	delete(d.reindexing, dk)
}

// takePendingReindex hands the running pass the chunks asked for since it last looked,
// or ends the pass (nil) when there are none.
func (d *Document) takePendingReindex(dk reindexDocKey) map[string]struct{} {
	d.reindexMu.Lock()
	defer d.reindexMu.Unlock()
	pending := d.reindexing[dk]
	if len(pending) == 0 {
		delete(d.reindexing, dk)
		return nil
	}
	d.reindexing[dk] = map[string]struct{}{}
	return pending
}

// reindexChunks brings each chunk's index text, and its units', in line with the tree.
func (d *Document) reindexChunks(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, ids, types []string) {
	tenant := direntTenant(ctx)
	for i, id := range ids {
		d.reindexChunk(ctx, tenant, key, mscope, id, types[i])
		// A chunk's units carry its header too.
		d.reindexUnitsOf(ctx, tenant, mscope, key, id)
	}
}

// reindexChunkRechecks bounds how many times one chunk is re-derived because it changed
// while the pass was indexing it.
const reindexChunkRechecks = 3

// reindexChunk brings one chunk's index text in line with the tree.
//
// A WRITE CAN LAND WHILE THIS EMBEDS. A body write re-embeds its chunk itself
// (embedBody), and with a fast enough embedder stores that vector BEFORE this pass stores
// the one for the body it read earlier — which then overwrote the new text's vector with
// the old one's, until the chunk was next touched. A vector has no conditional write, so
// the pass re-derives the text AFTER storing and goes again when it changed. That makes
// the last write win: every writer changes the chunk before it stores its own vector, so
// a writer whose vector landed before ours changed the chunk before ours too and is seen
// by the re-derivation, and one that changes it later stores its vector after ours. The
// re-derivation reads the type from the store rather than trusting the pass's snapshot,
// so a type change racing the pass is caught the same way. Bounded, because a chunk
// rewritten continuously is indexed by each of its writers anyway.
func (d *Document) reindexChunk(ctx context.Context, tenant string, key sqlmem.ScopeKey, mscope store.MemoryScope, id, chunkType string) {
	bodyKey := chunkBodyKey(id)
	cb, err := d.readBody(ctx, mscope, key, id)
	if err != nil {
		slog.WarnContext(ctx, "document: re-index of a chunk could not read its body", "chunk_id", id, "err", err)
		return
	}
	text := d.chunkIndexText(ctx, key, id, chunkType, cb.Body)
	for recheck := 0; ; recheck++ {
		switch {
		case d.indexCurrent(ctx, tenant, mscope, docMemScopeID(mscope, key), bodyKey, text):
			return // nothing stored, so nothing newer was overwritten
		case text == "":
			// Nothing may stay indexed for a chunk that derives to nothing (see embedBody).
			_ = d.Store.MemoryEmbedDelete(ctx, tenant, mscope, docMemScopeID(mscope, key), bodyKey)
		case !d.embedText(ctx, tenant, mscope, docMemScopeID(mscope, key), bodyKey, text):
			slog.WarnContext(ctx, "document: re-index of a chunk: embed failed", "chunk_id", id)
			return
		}
		if recheck == reindexChunkRechecks {
			return
		}
		now, err := d.readBody(ctx, mscope, key, id)
		if err != nil {
			return
		}
		next := d.chunkIndexText(ctx, key, id, "", now.Body)
		if next == text {
			return
		}
		text = next
	}
}

// indexCurrent reports whether a row's stored vector already stands for text, from the
// configured embedder — so re-indexing it would cost an embedding call and change
// nothing. A text of "" is current when there is no vector at all.
func (d *Document) indexCurrent(ctx context.Context, tenant string, mscope store.MemoryScope, scopeID, rowKey, text string) bool {
	stored, err := d.Store.MemoryEmbedGet(ctx, tenant, mscope, scopeID, rowKey)
	if err != nil {
		return text == "" && isNotFound(err)
	}
	return text != "" && stored.EmbedText == text &&
		stored.Provider == d.Embedder.Provider() && stored.Model == d.Embedder.Model()
}

// waitReindex blocks until every background subtree re-index has finished. Tests use it
// to observe the end state of a large re-index.
func (d *Document) waitReindex() { d.reindexJobs.Wait() }
