package builtin

import (
	"context"
	"strings"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Access control on the chunk hits of a Memory search or recall.
//
// Chunk bodies share the memory keyspace, so a Memory search returns rows keyed
// doc.chunk: beside facts and notes. Document op=search leaves out every chunk
// whose document the caller's access-control set denies it reading
// (document_acl.go); without the same rule here, a Memory search is a second door
// to those documents. So a chunk hit is kept only when Document op=search would
// have kept it: the chunk belongs to a document, and the caller may read that
// document at every name it is filed under. A chunk with no document row is left
// out, as Document op=search leaves it out.
//
// WHICH HITS ARE CHECKED IS DECIDED BY THE KEY, NEVER BY THE ROW'S CLASS. A fact
// a consolidator homed in a chunk is a doc.chunk: row with provenance — it
// classifies as a fact, yet it sits in a document, and Document op=search hides
// it with the rest of a denied document. Choosing by class let it through.
//
// Only for a caller whose set CAN deny reading some document of the scope. A run
// with no set, or one whose set leaves the scope's documents alone, gets exactly
// the answer it got before: no lookup is made and nothing is dropped.

// documentHitReader is the Document tool's side: which of these chunks may the
// caller read. It owns the chunk → document mapping and the Path-tree names the
// rules are written against, so the Memory tool asks it.
type documentHitReader interface {
	// ReadableDocumentChunks returns the chunk ids among chunkIDs the caller on
	// ctx may read, in the memory scope (scope, scopeID). A chunk whose document
	// cannot be established is not readable.
	ReadableDocumentChunks(ctx context.Context, scope store.MemoryScope, scopeID string, chunkIDs []string) (map[string]bool, error)
}

// documentDeletedReader is the Document tool's answer to which chunks are deleted
// (RFC HW): kept for a restore, read by no one.
type documentDeletedReader interface {
	// DeletedDocumentChunks returns the chunk ids among chunkIDs, in the memory
	// scope (scope, scopeID), whose chunk row is marked deleted.
	DeletedDocumentChunks(ctx context.Context, scope store.MemoryScope, scopeID string, chunkIDs []string) (map[string]bool, error)
}

// documentReadLimited reports whether the caller's set can deny reading some
// document of (scope, scopeID) — the question newDocACL and limitsReading ask on
// the Document tool, asked without it so a server with no Document tool still
// answers it. Nil set: nothing is limited.
func documentReadLimited(ctx context.Context, scope store.MemoryScope, scopeID string) (bool, error) {
	eff := tools.CallerACL(ctx)
	if eff == nil {
		return false, nil
	}
	// The resource a rule is matched against needs the scope and, for a user
	// scope, its owner — the memory scope id is the user id there. limitsReading
	// never reaches the Document tool on this path (only a path-sensitive set
	// reads names, and that one answers "limited" before it would).
	a := &docACL{eff: eff, key: sqlmem.ScopeKey{Scope: string(scope), ScopeID: scopeID},
		pathSensitive: eff.HasInstanceRules("document", string(scope))}
	return a.limitsReading(ctx)
}

// documentRowDeleter is the Document tool's side of removing a document row by
// key: whether the caller may read, and may delete, the document holding a
// chunk. A consolidated fact's body row is a chunk of a document, so the Memory
// tool's delete by key is a second door to delete_document's question.
type documentRowDeleter interface {
	DocumentChunkRemoval(ctx context.Context, scope store.MemoryScope, scopeID, chunkID string) (readable, deletable bool, err error)
}

// documentDeleteLimited is documentReadLimited for the delete verb.
func documentDeleteLimited(ctx context.Context, scope store.MemoryScope, scopeID string) bool {
	eff := tools.CallerACL(ctx)
	if eff == nil {
		return false
	}
	a := &docACL{eff: eff, key: sqlmem.ScopeKey{Scope: string(scope), ScopeID: scopeID},
		pathSensitive: eff.HasInstanceRules("document", string(scope))}
	return a.pathSensitive || !tools.ACLFilterAllows(ctx, eff, "delete", a.resource(""))
}

// documentRowDelete is the access-control rule for removing the memory row key
// of (scope, scopeID). hidden: the row is a chunk body or derived unit of a
// document the caller may not read, so the removal answers as a missing key's
// does and removes nothing, as a get answers it (security re-audit 2026-11-04,
// B7e). denied: the caller may read that document but not delete it. A key
// outside the document namespace, or a caller whose set limits neither verb,
// asks nothing. deleter nil (no Document tool) fails closed.
func documentRowDelete(ctx context.Context, deleter documentRowDeleter, scope store.MemoryScope, scopeID, key string) (hidden, denied bool, err error) {
	chunkID := documentHitChunkID(key)
	if chunkID == "" {
		return false, false, nil
	}
	readLimited, err := documentReadLimited(ctx, scope, scopeID)
	if err != nil {
		return false, false, err
	}
	deleteLimited := documentDeleteLimited(ctx, scope, scopeID)
	if !readLimited && !deleteLimited {
		return false, false, nil
	}
	readable, deletable := false, false
	if deleter != nil {
		if readable, deletable, err = deleter.DocumentChunkRemoval(ctx, scope, scopeID, chunkID); err != nil {
			return false, false, err
		}
	}
	if readLimited && !readable {
		return true, false, nil
	}
	return false, deleteLimited && !deletable, nil
}

// DocumentRowDelete is documentRowDelete for the off-run key route
// (DELETE /v1/_memory/scopes/{scope}/{scope_id}/keys/{key}), which removes the
// same rows the Memory tool's delete does. docs as for UnreadableDocumentKeys.
func DocumentRowDelete(ctx context.Context, docs *Document, scope store.MemoryScope, scopeID, key string) (hidden, denied bool, err error) {
	var deleter documentRowDeleter
	if docs != nil {
		deleter = docs
	}
	return documentRowDelete(ctx, deleter, scope, scopeID, key)
}

// documentRowDeleteRefusal is the Memory tool's refusal of a denied removal.
func documentRowDeleteRefusal(op, key string) tools.Result {
	return errPermission(op+": the caller's access-control rules do not allow delete on the document holding "+key,
		"This row belongs to a document the caller may not delete; do not retry it.")
}

// rowDeleter is the Memory tool's Document side for a removal, or nil.
// Read at use, as hitReader is.
func (m *Memory) rowDeleter() documentRowDeleter {
	deleter, ok := m.DocumentFilters.(documentRowDeleter)
	if !ok {
		return nil
	}
	return deleter
}

// hitReader is the Memory tool's Document side, or nil when it has none.
// Read HERE, at use: boot assigns the resolver before it is fully bound.
func (m *Memory) hitReader() documentHitReader {
	reader, ok := m.DocumentFilters.(documentHitReader)
	if !ok {
		return nil
	}
	return reader
}

// readableDocumentHits returns a predicate over chunk ids: false for a chunk hit
// of (scope, scopeID) the caller may not read. A nil predicate means nothing
// is left out — the caller's set cannot deny anything here, or there are no
// document hits to ask about. reader nil: no Document tool to ask.
func readableDocumentHits(ctx context.Context, reader documentHitReader, scope store.MemoryScope, scopeID string, chunkIDs []string) (func(string) bool, error) {
	if len(chunkIDs) == 0 {
		return nil, nil
	}
	limited, err := documentReadLimited(ctx, scope, scopeID)
	if err != nil {
		return nil, err
	}
	if !limited {
		// A deleted chunk keeps its body row until the retention sweep, and the
		// keyword leg indexes that row: it is hidden from every caller, not only one
		// whose rules can deny reading (RFC HW Q13). One batched lookup; none when
		// there is no document hit (above). The limited path below drops deleted
		// chunks already: ReadableDocumentChunks reads live rows only.
		deleted, ok := reader.(documentDeletedReader)
		if !ok {
			return nil, nil
		}
		gone, err := deleted.DeletedDocumentChunks(ctx, scope, scopeID, chunkIDs)
		if err != nil || len(gone) == 0 {
			return nil, err
		}
		return func(id string) bool { return !gone[id] }, nil
	}
	if reader == nil {
		// Fail closed: with no Document tool there is no way to tell which
		// document a chunk belongs to, so none can be shown to be readable.
		return func(string) bool { return false }, nil
	}
	readable, err := reader.ReadableDocumentChunks(ctx, scope, scopeID, chunkIDs)
	if err != nil {
		return nil, err
	}
	return func(id string) bool { return readable[id] }, nil
}

// documentHitChunkID is the chunk a hit's key lies in — a chunk body's own id, or
// the chunk of a derived unit — or "" for a key outside the document namespace
// (a fact or note under its own key, a trace). Whatever the row's class.
func documentHitChunkID(key string) string {
	if id, ok := strings.CutPrefix(key, memrank.DocumentChunkKeyPrefix); ok {
		return id
	}
	id, _ := memrank.UnitChunkID(key)
	return id
}

// DropUnreadableSearchHits removes from res the chunk hits of (scope, scopeID)
// the caller on ctx may not read, as the Memory tool's search does: the off-run
// POST /v1/_memory/search shares it, so the two cannot drift. docs answers which
// document a chunk belongs to (nil: none can be shown readable to a caller whose
// set limits reading, and its document hits are dropped). inScope reports
// whether entry i is from that scope (nil: all are); call it once per scope a
// search read. Every index-aligned slice of res stays aligned, Scopes included.
// On an error res is left as it was, and the caller must fail the search
// rather than answer with hits it could not check.
func DropUnreadableSearchHits(ctx context.Context, docs *Document, scope store.MemoryScope, scopeID string,
	res *memrank.SearchResult, inScope func(int) bool) error {
	var reader documentHitReader
	if docs != nil {
		reader = docs
	}
	return dropUnreadableSearchHits(ctx, reader, scope, scopeID, res, inScope)
}

// UnreadableDocumentKeys returns the keys among keys, all of the memory scope
// (scope, scopeID), that the caller on ctx may not read: a chunk body or a
// derived unit whose document its set denies it reading, chosen by key as
// DropUnreadableSearchHits chooses. It is that function's rule for the routes
// that read memory rows by key rather than by search. nil: nothing is held back.
// docs as there; an error must fail the read.
func UnreadableDocumentKeys(ctx context.Context, docs *Document, scope store.MemoryScope, scopeID string, keys []string) (map[string]bool, error) {
	var reader documentHitReader
	if docs != nil {
		reader = docs
	}
	return unreadableDocumentKeys(ctx, reader, scope, scopeID, keys)
}

func unreadableDocumentKeys(ctx context.Context, reader documentHitReader, scope store.MemoryScope, scopeID string, keys []string) (map[string]bool, error) {
	var ids []string
	for _, k := range keys {
		if id := documentHitChunkID(k); id != "" {
			ids = append(ids, id)
		}
	}
	keep, err := readableDocumentHits(ctx, reader, scope, scopeID, ids)
	if err != nil || keep == nil {
		return nil, err
	}
	var out map[string]bool
	for _, k := range keys {
		if id := documentHitChunkID(k); id != "" && !keep(id) {
			if out == nil {
				out = map[string]bool{}
			}
			out[k] = true
		}
	}
	return out, nil
}

// dropUnreadableSearchHits is the Memory tool's DropUnreadableSearchHits, asking
// its own Document side.
func (m *Memory) dropUnreadableSearchHits(ctx context.Context, scope store.MemoryScope, scopeID string,
	res *memrank.SearchResult, inScope func(int) bool) error {
	return dropUnreadableSearchHits(ctx, m.hitReader(), scope, scopeID, res, inScope)
}

func dropUnreadableSearchHits(ctx context.Context, reader documentHitReader, scope store.MemoryScope, scopeID string,
	res *memrank.SearchResult, inScope func(int) bool) error {
	var ids []string
	for i, e := range res.Entries {
		if inScope != nil && !inScope(i) {
			continue
		}
		if id := documentHitChunkID(e.Key); id != "" {
			ids = append(ids, id)
		}
		// A merge dedup's folded rows are checked as hits of their own: their key
		// and text ride in the kept hit's value.
		for _, k := range memrank.MergedFromKeys(e.Value) {
			if id := documentHitChunkID(k); id != "" {
				ids = append(ids, id)
			}
		}
	}
	keep, err := readableDocumentHits(ctx, reader, scope, scopeID, ids)
	if err != nil || keep == nil {
		return err
	}
	// The in-process backend withholds unreadable rows before its dedup, so
	// none is folded in; this is for a backend that merges where that check
	// cannot reach (a remote service).
	for i := range res.Entries {
		if inScope == nil || inScope(i) {
			res.Entries[i].Value = memrank.DropMergedFrom(res.Entries[i].Value, func(k string) bool {
				id := documentHitChunkID(k)
				return id != "" && !keep(id)
			})
		}
	}
	compactSearchHits(res, func(i int, key string) bool {
		if inScope == nil || inScope(i) {
			if id := documentHitChunkID(key); id != "" && !keep(id) {
				return false
			}
		}
		return true
	})
	return nil
}

// dropUnreadableRecallHits is dropUnreadableSearchHits for a recall's facts.
func (m *Memory) dropUnreadableRecallHits(ctx context.Context, scope store.MemoryScope, scopeID string,
	res *memrank.RecallResult, inScope func(int) bool) error {
	var ids []string
	for i, f := range res.Facts {
		if inScope != nil && !inScope(i) {
			continue
		}
		if id := documentHitChunkID(f.ID); id != "" {
			ids = append(ids, id)
		}
	}
	keep, err := readableDocumentHits(ctx, m.hitReader(), scope, scopeID, ids)
	if err != nil || keep == nil {
		return err
	}
	kept := res.Facts[:0:0]
	for i, f := range res.Facts {
		if inScope == nil || inScope(i) {
			if id := documentHitChunkID(f.ID); id != "" && !keep(id) {
				continue
			}
		}
		kept = append(kept, f)
	}
	res.Facts = kept
	return nil
}

// DropDocumentHits removes from res every document-plane hit — a chunk body,
// a fact homed in one, or a derived unit — among the results inScope selects
// (nil: all of them), for a caller that may read the scope's memory but not
// its documents.
func DropDocumentHits(res *memrank.SearchResult, inScope func(int) bool) {
	for i := range res.Entries {
		if inScope == nil || inScope(i) {
			res.Entries[i].Value = memrank.DropMergedFrom(res.Entries[i].Value, isDocumentKey)
		}
	}
	compactSearchHits(res, func(i int, key string) bool {
		return (inScope != nil && !inScope(i)) || documentHitChunkID(key) == ""
	})
}

// DocumentKeys returns the keys among keys that lie in the document plane — a
// chunk body, a fact homed in one, or a derived unit: DropDocumentHits' rule, as
// a SearchQuery.Withhold answer for a caller that may not read the scope's
// documents at all.
func DocumentKeys(keys []string) map[string]bool {
	var out map[string]bool
	for _, k := range keys {
		if isDocumentKey(k) {
			if out == nil {
				out = map[string]bool{}
			}
			out[k] = true
		}
	}
	return out
}

func isDocumentKey(key string) bool { return documentHitChunkID(key) != "" }

// withholdUnreadable is the Memory tool's SearchQuery.Withhold: the rows of a
// document the caller may not read, the rule dropUnreadableSearchHits applies,
// asked before the backend's dedup and rerank instead of after them.
func (m *Memory) withholdUnreadable(ctx context.Context, scope store.MemoryScope, scopeID string, keys []string) (map[string]bool, error) {
	return unreadableDocumentKeys(ctx, m.hitReader(), scope, scopeID, keys)
}

// compactSearchHits keeps the results keep accepts, in order, with their
// parallel rank scores, matched units and scopes. keep(i) is asked before
// anything at index i is overwritten, and writes land at n <= i only, so it
// may read the unmoved scope of every later index.
func compactSearchHits(res *memrank.SearchResult, keep func(i int, key string) bool) {
	n := 0
	for i, e := range res.Entries {
		if !keep(i, e.Key) {
			continue
		}
		res.Entries[n] = e
		if i < len(res.RankScores) {
			res.RankScores[n] = res.RankScores[i]
		}
		if i < len(res.MatchedUnits) {
			res.MatchedUnits[n] = res.MatchedUnits[i]
		}
		if i < len(res.Scopes) {
			res.Scopes[n] = res.Scopes[i]
		}
		n++
	}
	res.Entries = res.Entries[:n]
	if len(res.RankScores) > n {
		res.RankScores = res.RankScores[:n]
	}
	if len(res.MatchedUnits) > n {
		res.MatchedUnits = res.MatchedUnits[:n]
	}
	if len(res.Scopes) > n {
		res.Scopes = res.Scopes[:n]
	}
}
