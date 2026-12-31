package builtin

import (
	"context"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// maxSourceSpanLookup bounds the IN list. recall itself caps at 50 hits, so this
// is headroom rather than a policy — it exists so a future caller raising the cap
// cannot turn one recall into an unbounded query.
const maxSourceSpanLookup = 64

// SourceSpansFor returns the verbatim source span recorded for each recalled
// fact, keyed by the fact's id.
//
// WHY THIS EXISTS (RFC CV P1). Every system that scores well on long-conversation
// QA keeps the episode reachable from the fact: Graphiti's facts point at their
// source episode, MemGPT's recall memory IS the transcript. loomcycle's own
// numbers say the same thing louder than any of them — the raw-turns arm answers
// temporal questions at 0.873 while the distilled-facts arm answers them at 0.18.
// The information exists; distillation discards it.
//
// ⚠️ RFC CV P1 SAYS THE POINTER IS `session_id` / `event_seq` AND THAT IS NOT WHAT
// IS POPULATED. Measured on a live rig, 87 rows of chunk_memory_meta: session_id 0,
// event_seq 0, run_id 87 — and `source_quote` 76 (87%). So the plan's stated
// reach-through (resolve a session event through History) has no data behind it,
// while the span it wanted to reach is ALREADY STORED on the fact. This reads what
// exists instead of resolving what does not, which makes P1's first slice a
// projection rather than a new lookup path.
//
// The span is what the temporal case needs, because it is stored with its own
// leading timestamp — e.g. `user: [1:56 pm on 8 May, 2023] Caroline: …`. A
// distilled sentence that dropped "last week" is undatable; its span is not.
//
// A fact's id from recall IS the k/v key, and a fact chunk's `natural_key` is that
// key verbatim — the bundle keeps one key space for both stores precisely so they
// cannot drift. That is the join, and it needs no new column.
//
// Returns nil on any failure. A missing span must degrade to "no span" rather than
// failing the recall: the distilled fact is still a valid answer, and an error here
// would trade a working retrieval for a provenance nicety.
// FactSource is what a recalled fact can say about where it came from: the
// verbatim span, and a POINTER an operator or agent can follow to the whole
// conversation.
//
// The span alone answers "what was said"; the pointer answers "where is the
// rest of it", and those are different questions. A span is one sentence by
// design (capped at write time), so without the pointer a reader who needs
// surrounding context has nowhere to go.
//
// RunID rather than a session id, and that is measured: across 1,096
// fact-provenance rows on a live store, run_id was 100% populated and
// session_id 0% — the queue enqueues with the ingesting run's id and there is no
// session-id helper on the tools context. runs.session_id is one hop away for a
// caller that needs the session.
type FactSource struct {
	Span  string
	RunID string
	// SessionID is the CHAT the fact was distilled from, and it is what makes the
	// pointer followable: History window takes it plus the span and returns the turn
	// the fact came from with its neighbours.
	//
	// It was 0% populated when this file was written, which is why the first slice
	// projected the span alone. It is populated now — the entity writer takes
	// source_session_id from the consolidator and from the drained pending row — so
	// the reach-through the plan asked for has data behind it at last.
	SessionID string
	// ObservedAt is WHEN THE FACT WAS OBSERVED, in unix nanoseconds; 0 = not recorded.
	//
	// It is carried here rather than left in the store because recall had no date on
	// it at all, and that is what "when did X happen" needs. The span was supposed to
	// cover this — its own comment claims it "carries the turn's own leading
	// timestamp" — but measured on a live store only 36 of 111 spans (32%) actually
	// did: splitting a turn on sentence punctuation leaves the stamp on the FIRST
	// sentence and strips it from every later one. observed_at is on 263 of 303 facts
	// (87%), which is the coverage the span was believed to have.
	ObservedAt int64
	// ValidAt is WHEN THE FACT BECAME TRUE IN THE WORLD, in unix nanoseconds; 0 = not
	// recorded. Distinct from ObservedAt, which is when it was SAID.
	//
	// "Yesterday I met them in Boston", said on the 4th, is observed_at the 4th and
	// valid_at the 3rd — and the 3rd is what a later question about it asks. The
	// field was SET-ONLY: writable through upsert and never returned by recall, so
	// the one field that answers "when did it happen" was unreachable to the reader.
	//
	// ⚠️ It carries DISTINCT information rarely. On the reference store 89 of 303
	// facts have it and only ELEVEN differ from observed_at — the rest record the
	// same instant twice. That is why this is a read fix and not a coverage
	// campaign; see RFC DF P3.
	ValidAt int64
	// SourceChunkID / SourceDocumentID are the document passage a fact was taken
	// from (its derived_from statement, RFC FN P3a), the document twin of
	// SessionID: Document op=get_chunk reads the passage the span sits in.
	SourceChunkID    string
	SourceDocumentID string
}

func SourceSpansFor(ctx context.Context, sm *sqlmem.Manager, tenantID string,
	scope store.MemoryScope, scopeID string, factIDs []string) map[string]FactSource {
	if sm == nil || len(factIDs) == 0 {
		return nil
	}
	// The chunks live on the document plane (Document.docSQL).
	sm = sm.DocPlane()
	key, ok := docScopeKeyFor(tenantID, scope, scopeID)
	if !ok {
		return nil
	}
	keys := make([]any, 0, len(factIDs))
	seen := make(map[string]bool, len(factIDs))
	for _, id := range factIDs {
		// Only k/v-keyed facts can join: a document-chunk hit's id is a chunk id,
		// which is not a natural_key and would match nothing.
		if id == "" || seen[id] || !strings.HasPrefix(id, "memory/") {
			continue
		}
		seen[id] = true
		keys = append(keys, id)
		if len(keys) >= maxSourceSpanLookup {
			break
		}
	}
	if len(keys) == 0 {
		return nil
	}
	// A row with a pointer but no span is still worth returning: the reference is
	// followable even when the span was never derived, which is the common shape
	// before a verification pass runs. The old query required a non-empty span
	// and so hid those rows entirely.
	//
	// The source passage and its document come from ONE edge, the newest: two
	// independent lookups could each pick a different edge of a fact written
	// before facts kept a single source, and name a chunk in a document it is
	// not in.
	stmt := `SELECT m.natural_key, coalesce(m.source_quote, ''), coalesce(m.run_id, ''), coalesce(m.session_id, ''), ` +
		`coalesce(m.observed_at, 0), coalesce(m.valid_at, 0), coalesce(src.to_id, ''), coalesce(sc.document_id, '') ` +
		`FROM chunk_memory_meta m ` +
		`LEFT JOIN chunk_edges src ON src.id = (SELECT e.id FROM chunk_edges e WHERE e.from_id = m.chunk_id AND e.kind = 'derived_from' ` +
		`ORDER BY e.created_at DESC, e.id DESC LIMIT 1) ` +
		`LEFT JOIN chunks sc ON sc.deleted_at IS NULL AND sc.id = src.to_id ` +
		`WHERE m.natural_key IN (` +
		strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + `)`
	res, err := sm.Query(readsCreateNothing(ctx), key, sm.Rebind(stmt), keys)
	if err != nil || res == nil {
		return nil
	}
	out := make(map[string]FactSource, len(res.Rows))
	for _, row := range res.Rows {
		if len(row) < 8 {
			continue
		}
		nk, span, runID, sessionID := asStr(row[0]), asStr(row[1]), asStr(row[2]), asStr(row[3])
		observedAt, _ := asInt64(row[4])
		validAt, _ := asInt64(row[5])
		// A row with neither a span nor a pointer nor a date says nothing, so it is
		// dropped; any one of them alone is still useful and is kept. The date joined
		// this test rather than being folded into the old one: a fact whose span was
		// never derived but whose observation time WAS recorded is exactly the row
		// this change exists to stop discarding.
		srcChunk, srcDoc := asStr(row[6]), asStr(row[7])
		if nk == "" || (span == "" && runID == "" && sessionID == "" && observedAt == 0 && validAt == 0 && srcChunk == "") {
			continue
		}
		out[nk] = FactSource{Span: span, RunID: runID, SessionID: sessionID,
			ObservedAt: observedAt, ValidAt: validAt, SourceChunkID: srcChunk, SourceDocumentID: srcDoc}
	}
	return out
}

// withholdUnreadableSources drops the document pointer from every span whose
// source passage the caller on ctx may not read, as a Memory search leaves that
// passage out (memory_document_acl.go): the fact is the caller's to read, the
// place it was taken from need not be. A fault in the check withholds every
// pointer — the recall still answers, without the provenance nicety.
func withholdUnreadableSources(ctx context.Context, reader documentHitReader, scope store.MemoryScope, scopeID string, spans map[string]FactSource) {
	var ids []string
	for _, sp := range spans {
		if sp.SourceChunkID != "" {
			ids = append(ids, sp.SourceChunkID)
		}
	}
	keep, err := readableDocumentHits(ctx, reader, scope, scopeID, ids)
	if err == nil && keep == nil {
		return
	}
	for k, sp := range spans {
		if sp.SourceChunkID != "" && (err != nil || !keep(sp.SourceChunkID)) {
			sp.SourceChunkID, sp.SourceDocumentID = "", ""
			spans[k] = sp
		}
	}
}
