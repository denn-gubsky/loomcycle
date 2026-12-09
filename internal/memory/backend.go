package memory

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Backend is the RFC I (MR-2) pluggability seam between the Memory tool
// and the storage substrate. The Memory tool routes its data operations
// through a Backend instead of calling store.Store directly, so MR-3's
// MemoryBackendDef and any future server-side backend can plug in
// behind the same six methods.
//
// The default implementation is the in-process backend
// (internal/memory/backends/inprocess), which delegates to a store.Store
// + loomcycle's Embedder. It is the unconditional fallback and is
// behaviorally identical to the pre-MR-2 direct-store path.
//
// Scope of MR-2 — what is and is NOT on the interface:
//
//   - Get / Set / Delete / List / Search / Stats are here.
//   - Incr is NOT: it is an in-process-only atomic op the tool keeps
//     calling on store.Store directly (MemoryIncrement). A server-side
//     backend has its own atomicity story; routing it through here would
//     leak that detail into MR-2.
//   - BulkInsert is NOT: deferred to MR-5 eval-seeding.
//   - The reducer ops (merge / append_dedupe / bounded_list) stay on the
//     tool via store.MemoryAtomicUpdate — they are read-modify-write
//     primitives, not part of the six-op data surface MR-3/MR-4 plug into.
//
// Search and Set own the embedding work: an in-process backend embeds
// query/value text via loomcycle's Embedder; a remote backend embeds
// server-side. The tool no longer touches the Embedder for these paths
// (it keeps the field only for the upfront misconfiguration pre-flight).
type Backend interface {
	// Get reads one entry. Returns *store.ErrNotFound for both a missing
	// and an expired key (the caller renders {"value": null}).
	Get(ctx context.Context, scope store.MemoryScope, scopeID, key string) (store.MemoryEntry, error)

	// Set writes (or overwrites) one entry. When opts.Embed is set the
	// backend ALSO produces and stores an embedding. The embedding is a
	// best-effort companion to the k/v row: a transient embedder failure
	// AFTER the k/v lands does NOT roll back — it surfaces via
	// SetResult.EmbedWarning with SetResult.Embedded=false. A PERMANENT
	// misconfiguration (no embedder, no vector support) is refused via
	// the returned error BEFORE any k/v write (a typed *store.MemoryError
	// so the tool can render the exact same upfront-refusal message).
	Set(ctx context.Context, scope store.MemoryScope, scopeID, key string, value json.RawMessage, opts SetOptions) (SetResult, error)

	// Delete removes an entry. Returns whether a row existed.
	Delete(ctx context.Context, scope store.MemoryScope, scopeID, key string) (bool, error)

	// List enumerates entries under (scope, scopeID) with an optional key
	// prefix, capped at limit. truncated reports whether more rows matched
	// than were returned.
	List(ctx context.Context, scope store.MemoryScope, scopeID, prefix string, limit int) (entries []store.MemoryEntry, truncated bool, err error)

	// Search embeds q.QueryText, runs the Top-K cosine search (with the
	// over-fetch pool a hybrid rank needs), applies the MR-1 RankConfig,
	// runs the MR-5 search-time dedup, trims to q.TopK, and returns the
	// ranked entries. The backend owns the embed step. Dedup runs AFTER
	// ranking and BEFORE the trim so the highest-ranked member of a
	// duplicate cluster survives (RFC I Decision 2); a zero-value
	// DedupConfig (Enabled=false) is the zero-regression no-op. Refuses
	// with a typed *store.MemoryError when vectors are unsupported, no
	// embedder is configured, or a dimension mismatch is detected — the
	// tool renders these unchanged.
	Search(ctx context.Context, scope store.MemoryScope, scopeID string, q SearchQuery, rank RankConfig, dedup DedupConfig) (SearchResult, error)

	// Stats returns per-(provider, model) embedding row counts for the
	// scope. Backs the admin embed-stats view in later slices.
	Stats(ctx context.Context, scope store.MemoryScope) (store.MemoryEmbedStats, error)
}

// SetOptions carries the write-side knobs for Backend.Set.
type SetOptions struct {
	// TTL > 0 sets an expiry; <= 0 means no expiry (or keep existing on
	// update), matching store.MemorySet's contract.
	TTL time.Duration
	// Embed requests an embedding alongside the k/v row.
	Embed bool
	// EmbedText is the text to embed when Embed is set. Empty falls back
	// to the JSON-stringified value (the pre-MR-2 persistEmbedding rule).
	EmbedText string
	// Provenance (RFC BL) records where this fact came from — set by a
	// consolidation write. A zero value takes the plain k/v write path, so
	// every pre-existing caller is byte-identical.
	Provenance store.MemoryProvenance
	// ObservedAt dates the row: when the remembered thing was SAID (RFC CL), as
	// distinct from when it is being written. Zero leaves the row undated, and
	// undated is correct whenever the caller does not actually know.
	ObservedAt time.Time
	// ValidAt / InvalidAt are when the thing was TRUE, as distinct from when it was
	// said (RFC CL phase 2). Half-open: a zero InvalidAt means still true.
	ValidAt   time.Time
	InvalidAt time.Time
}

// SetResult reports the embedding outcome of a Set. For a non-embed write
// both fields are zero and the caller omits the embedded/embed_warning
// keys entirely (preserving the pre-MR-2 response shape). For an embed
// write, Embedded reflects success; on a transient failure Embedded is
// false and EmbedWarning carries the (non-fatal) reason.
type SetResult struct {
	Embedded     bool
	EmbedWarning string
}

// SearchQuery is the input to Backend.Search. The backend embeds
// QueryText internally (in-process via the Embedder; server-side for
// a remote service), so the tool passes text, never a vector.
type SearchQuery struct {
	QueryText string
	Prefix    string
	TopK      int

	// Sources names WHICH KINDS of remembered thing may be returned (RFC BW). Empty
	// means "no restriction" — every existing caller therefore behaves exactly as
	// before.
	//
	// It exists because the memory keyspace is shared: Document chunk bodies live in
	// the same (tenant, scope, scope_id) partition under a reserved prefix, and once
	// RFC BU embedded them they became indistinguishable from an agent's own facts in
	// a vector search. Measured on the reference deployment, a medication question
	// returned seven document chunks in ten hits, with a horizontal rule outranking
	// the fact that held the answer.
	//
	// A NAMED SELECTOR rather than a prefix the caller supplies: the failure this
	// answers is an agent not knowing a reserved string, so requiring it to know one
	// would answer the symptom. Prefix remains for callers that genuinely want to
	// narrow by key.
	Sources []Source

	// When bounds the rows' OBSERVED time (RFC CL). The zero value constrains
	// nothing, so a caller that never mentions time is unaffected.
	When ObservedWindow

	// Rerank is the agent's opt-in listwise rerank. The zero value asks for none.
	// Set by the tool from the agent definition, never from tool input.
	Rerank RerankOptions

	// NoUnits makes the search ignore Document derived search units entirely (an
	// agent's `memory_units: false`). The zero value USES them wherever they exist,
	// which is only where an operator chose to generate them.
	NoUnits bool

	// IDs / ExcludeIDs restrict the search to (or away from) rows whose id segment
	// — the key text after Prefix up to the next ':' — is in the list; see
	// store.MemorySearchFilter.IDs. Set by Document op=search from a resolved
	// structural filter: chunk ids, which also select those chunks' derived units.
	// Empty constrains nothing.
	IDs        []string
	ExcludeIDs []string

	// Documents, when set, adds a second leg to the search: the document prose of
	// ANOTHER scope of the same tenant, searched with the same query and fused
	// with this scope's results into one ranked list. Nil — the default — is a
	// search of this scope only, exactly as before. Only the in-process backend
	// serves it; the caller has authorized the leg's scope.
	Documents *DocumentsLeg

	// Withhold, when set, names the rows the caller may not see: given keys of
	// one memory scope, it returns those to leave out. The in-process backend asks
	// it over each store leg's ranked list (once per scope and round) and drops
	// the named rows BEFORE the lists are fused or merged, so ranks are taken
	// over visible rows only: the fused score, rank_score, truncated, the time
	// report's counts, dedup_dropped and the rerank's candidates are what a
	// search over the corpus without those rows reports, a merge dedup cannot
	// fold a withheld row's text into a kept hit, and a rerank model is never
	// shown one. A list that loses rows is refilled by asking the legs once more
	// at the store's widest window (51 rows); a leg with more withheld rows than
	// that headroom comes back short. An error fails the search. nil withholds
	// nothing and costs nothing. Set by the caller from its own authority (the
	// document access check), never from tool input. A backend that cannot apply
	// it (a remote service) ignores it, so the caller still filters what comes
	// back.
	Withhold WithholdFunc
}

// WithholdFunc is SearchQuery.Withhold: the keys among keys, all of the memory
// scope (scope, scopeID), to leave out of a search.
type WithholdFunc func(ctx context.Context, scope store.MemoryScope, scopeID string, keys []string) (map[string]bool, error)

// DocumentsLeg is a documents-only search leg in another scope of the run's
// tenant: an agent's own memory in one scope, its reference corpus in another,
// ranked together. The tenant is never carried here — the backend takes it from
// the run, as for every other read.
type DocumentsLeg struct {
	Scope   store.MemoryScope
	ScopeID string
	// IDs / ExcludeIDs restrict the leg to (or away from) these chunks, as
	// SearchQuery.IDs / ExcludeIDs do: a resolved document filter.
	IDs        []string
	ExcludeIDs []string
}

// Query is the leg's own query: the primary query's text, window, rerank and
// unit settings, over document prose only, restricted by the leg's id lists.
// It carries no prefix (the primary's key prefix names keys of its own scope)
// and no further leg.
func (l *DocumentsLeg) Query(primary SearchQuery) SearchQuery {
	return SearchQuery{
		QueryText:  primary.QueryText,
		TopK:       primary.TopK,
		Sources:    []Source{SourceDocuments},
		When:       primary.When,
		Rerank:     primary.Rerank,
		NoUnits:    primary.NoUnits,
		IDs:        l.IDs,
		ExcludeIDs: l.ExcludeIDs,
	}
}

// CanReturnDocuments reports whether this query can return Document chunk bodies:
// its key prefix must overlap the chunk namespace, and its source selector (empty
// = unrestricted) must admit documents.
func (q SearchQuery) CanReturnDocuments() bool {
	if q.Prefix != "" && !strings.HasPrefix(q.Prefix, DocumentChunkKeyPrefix) &&
		!strings.HasPrefix(DocumentChunkKeyPrefix, q.Prefix) {
		return false // e.g. prefix "notes/": nothing it can match is a chunk body
	}
	if len(q.Sources) == 0 {
		return true
	}
	for _, s := range q.Sources {
		if s == SourceDocuments {
			return true
		}
	}
	return false
}

// CanReturn reports whether this query can return rows of source s. It mirrors what
// Filter lets through:
//   - documents: as CanReturnDocuments;
//   - facts and notes: any selector that names them, or none at all — unless a key
//     prefix confines the search to the chunk or the trace namespace;
//   - traces: only a selector that asks for them, since an unfiltered search
//     excludes them — and not under a prefix outside their namespace.
func (q SearchQuery) CanReturn(s Source) bool {
	switch s {
	case SourceDocuments:
		return q.CanReturnDocuments()
	case SourceTraces:
		if !q.asks(SourceTraces) {
			return false
		}
		return q.Prefix == "" || strings.HasPrefix(q.Prefix, store.TraceTurnKeyPrefix) ||
			strings.HasPrefix(store.TraceTurnKeyPrefix, q.Prefix)
	case SourceFacts, SourceNotes:
		if q.Prefix != "" && (strings.HasPrefix(q.Prefix, DocumentChunkKeyPrefix) ||
			strings.HasPrefix(q.Prefix, store.TraceTurnKeyPrefix)) {
			return false
		}
		return len(q.Sources) == 0 || q.asks(s)
	}
	return false
}

func (q SearchQuery) asks(s Source) bool {
	for _, x := range q.Sources {
		if x == s {
			return true
		}
	}
	return false
}

// RerankAllowed reports whether a rerank limited to sources (the operator's
// memory.reranker.sources; empty = DefaultRerankSources) may reorder this search: it
// may when the search can return at least one of them. With the default this is
// exactly CanReturnDocuments, the rule the rerank shipped with.
func (q SearchQuery) RerankAllowed(sources []Source) bool {
	if len(sources) == 0 {
		sources = DefaultRerankSources
	}
	for _, s := range sources {
		if q.CanReturn(s) {
			return true
		}
	}
	// A documents leg puts document prose in the same pool, so the rerank may
	// reorder that pool whenever it could reorder the leg on its own.
	return q.Documents != nil && q.Documents.Query(q).RerankAllowed(sources)
}

// DefaultRerankSources is what a rerank may reorder when the operator names nothing:
// documents, the only kind it was measured on when it shipped.
var DefaultRerankSources = []Source{SourceDocuments}

// RerankRefusalReason is the reason a search RerankAllowed refuses reports: the
// original not_a_document_search under the default sources (so every existing
// deployment reads exactly what it did), source_not_enabled under any other list.
func RerankRefusalReason(sources []Source) string {
	if len(sources) == 0 || (len(sources) == 1 && sources[0] == SourceDocuments) {
		return RerankNotDocumentSearch
	}
	return RerankSourceNotEnabled
}

// Source is one kind of remembered thing a search may return.
type Source string

const (
	// SourceFacts is memory a consolidator DISTILLED — it has provenance, so a
	// server-known writer stands behind it. It does NOT include notes; that
	// predates the facts/notes split and reading it that way is what let recall's
	// default drop every directly-written row.
	SourceFacts Source = "facts"
	// SourceNotes is memory an agent wrote directly with `set` — no provenance, so no
	// server-known writer distilled it.
	SourceNotes Source = "notes"
	// SourceDocuments is Document chunk bodies — prose written down in a document,
	// which is NOT the same claim as something the user said.
	SourceDocuments Source = "documents"
	// SourceTraces is raw conversation turns — the material facts and notes were
	// derived FROM, indexed so "what did we actually say" is answerable.
	//
	// OPT-IN ONLY, and it is the one source that behaves this way. See Filter.
	SourceTraces Source = "traces"
)

// ErrSourcesNotExpressible is returned for a source set that cannot be rendered as a
// single conjunctive predicate — see SearchQuery.Filter.
var ErrSourcesNotExpressible = errors.New(
	"memory: this combination of sources cannot be filtered in one query. " +
		"The document namespace and the provenance split are independent dimensions, so " +
		"mixing documents with only ONE of facts/notes would need a disjunction the store " +
		"does not build. Use [facts], [notes], [facts,notes], [documents], or all three")

// ErrTracesNotCombinable refuses traces alongside any other source.
//
// Same reason as the refusal above and a stricter case of it: the trace namespace is
// a third independent dimension, and mixing it with any other selector needs a
// disjunction the store does not build. It is also not a combination anyone has
// wanted — traces answer "what was said", every other source answers "what is
// known", and a result set fusing the two ranks raw turns against the facts
// distilled from them.
var ErrTracesNotCombinable = errors.New(
	"memory: sources=[traces] must be asked for on its own. Raw turns are the material " +
		"the other sources were derived from, so a combined query ranks a turn against " +
		"the fact extracted from it. Ask for traces in their own query")

// ErrSourcesUnrecognised is returned when a caller named sources and NONE of them
// were understood.
//
// Unknown values on their own are still dropped — see ParseSources — but dropping
// ALL of them is different in kind. `sources` NARROWS, so its empty value means "no
// selector", and every op treats that as its default: `search` widens to every plane
// and `recall` falls back to facts. A caller who typed one wrong name therefore does
// not get a smaller result set, it gets the DEFAULT one, while believing it filtered.
// That has now cost two live investigations (notes, then traces), so it is refused.
var ErrSourcesUnrecognised = errors.New(
	"memory: none of the requested sources were recognised. Valid values are " +
		"facts, notes, documents and traces — a misspelt selector would otherwise be " +
		"dropped and silently widen the query to its default instead of narrowing it")

// ParseSources maps wire strings onto the typed selector, for EVERY surface.
//
// ⚠️ ONE PARSER, DELIBERATELY. This mapping used to be hand-copied into the in-band
// Memory tool and into POST /v1/_memory/search, and the two drifted twice: `notes`
// was absent from the tool's copy, and `traces` was never added to the HTTP one, so
// the same selector meant different things depending on which surface a caller used
// and a trace search came back quietly full of facts. Two copies of a predicate that
// decides which rows get DROPPED is the shape of that bug, so there is now one.
//
// Unknown values are DROPPED when at least one value IS understood, which keeps a
// newer caller's additive value from breaking an older runtime. When nothing is
// understood the call is refused instead — see ErrSourcesUnrecognised for why those
// two cases differ.
func ParseSources(in []string) ([]Source, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]Source, 0, len(in))
	for _, v := range in {
		switch s := Source(strings.ToLower(strings.TrimSpace(v))); s {
		case SourceFacts, SourceNotes, SourceDocuments, SourceTraces:
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, ErrSourcesUnrecognised
	}
	return out, nil
}

// Filter renders the requested sources as the store-level predicate.
//
// The two dimensions are INDEPENDENT: whether a row is in the document namespace (a
// key prefix) and whether it carries provenance (a column). Every combination this
// returns is therefore a conjunction, which is what a single indexed query can apply
// with the LIMIT after the predicate.
//
// TWO COMBINATIONS ARE REFUSED rather than approximated: documents together with only
// ONE of facts/notes needs `(key LIKE doc) OR (key NOT LIKE doc AND provenance…)` — a
// disjunction across both dimensions. It could be built, and it is deliberately not,
// because the honest alternatives were worse: silently widening to "everything" would
// hand back rows the caller excluded while it believed the filter applied, which is
// the failure RFC BW §6 exists to prevent. Refusing names the supported sets instead.
// Both refused combinations are also odd requests ("my facts and my documents but not
// my notes"); if one turns out to be real, the disjunction is the fix.
func (q SearchQuery) Filter() (store.MemorySearchFilter, error) {
	f, err := q.selectorFilter()
	if err != nil {
		return f, err
	}
	return q.withUnitExclusion(f), nil
}

// idsPrefixes is where the id lists apply. A query on exactly the chunk (or the
// unit) namespace holds every row to them, segment after its prefix — the
// single-namespace rule Document op=search relies on. Any other query with a list
// can reach more than chunk bodies (facts, notes, units in the main legs) or names
// a prefix the segment cannot be cut after, so the lists are confined to the
// document class of both namespaces and everything else passes them.
func (q SearchQuery) idsPrefixes() []string {
	if (len(q.IDs) == 0 && len(q.ExcludeIDs) == 0) ||
		q.Prefix == DocumentChunkKeyPrefix || q.Prefix == DocumentUnitKeyPrefix {
		return nil
	}
	return []string{DocumentChunkKeyPrefix, DocumentUnitKeyPrefix}
}

// selectorFilter is Filter without the derived-unit rule (see withUnitExclusion).
func (q SearchQuery) selectorFilter() (store.MemorySearchFilter, error) {
	// The RFC CL window and the id lists are applied FIRST so they survive every
	// return path below. Filter has several early exits (no selector,
	// documents-only, the refusal), and attaching a predicate at each one is how it
	// ends up honoured on some queries and silently dropped on others.
	f := q.When.Filter(store.MemorySearchFilter{KeyPrefix: q.Prefix, IDs: q.IDs, ExcludeIDs: q.ExcludeIDs, IDsPrefixes: q.idsPrefixes()})
	var facts, notes, docs, traces bool
	for _, s := range q.Sources {
		switch s {
		case SourceFacts:
			facts = true
		case SourceNotes:
			notes = true
		case SourceDocuments:
			docs = true
		case SourceTraces:
			traces = true
		}
	}

	// TRACES ARE EXCLUDED UNLESS ASKED FOR, and this is the one selector whose
	// DEFAULT is exclusion rather than inclusion.
	//
	// The off-run search deliberately has no default sources — an empty selector
	// means "every plane", because it answers "where did I record this". Letting a
	// new class into the keyspace would therefore change every existing unfiltered
	// search silently, and traces would dominate what they changed it to: they are
	// far more numerous than facts and lexically overlap them by construction, since
	// the facts were extracted from them. So an unfiltered search stays byte-identical
	// to what it returned before this class existed.
	//
	// The asymmetry with `documents` is deliberate: a document is authored content, a
	// trace is raw material. The derived layer wins by default and the evidence is one
	// query away.
	if !traces {
		f.ExcludeTracePrefix = store.TraceTurnKeyPrefix
	} else if facts || notes || docs {
		return store.MemorySearchFilter{}, ErrTracesNotCombinable
	} else {
		// Traces alone. An explicit prefix from the caller still wins, the same
		// precedence the documents branch gives it.
		if f.KeyPrefix == "" {
			f.KeyPrefix = store.TraceTurnKeyPrefix
		}
		return f, nil
	}

	if !facts && !notes && !docs {
		return f, nil // no selector: constrain nothing but the traces excluded above
	}
	memory := facts || notes
	if docs && memory && !(facts && notes) {
		return store.MemorySearchFilter{}, ErrSourcesNotExpressible
	}
	switch {
	case docs && !memory:
		// An explicit prefix wins if the caller set one; otherwise scope to documents.
		if f.KeyPrefix == "" {
			f.KeyPrefix = DocumentChunkKeyPrefix
		}
		// AND provenance-free. The prefix alone selects every chunk body, facts
		// included, so "documents" used to return distilled facts — and the label
		// agreed with the filter only because both were wrong in the same way. A
		// fact's body row now carries an origin, so excluding provenance is what
		// makes this selector mean prose. An imported document's body carries the
		// import origin, which is not a fact's (store.IsFactOrigin), so it stays here.
		f.Provenance = store.ProvenanceAbsent
	case facts && !notes:
		f.Provenance = store.ProvenanceRequired
		if !FactsAreChunkHomed {
			// Still dual-written: the SAME fact exists as its k/v row and as its
			// chunk body, and since both carry an origin, provenance alone matches
			// both. Excluding the chunk namespace picks exactly one of the pair.
			f.ExcludeKeyPrefix = DocumentChunkKeyPrefix
		}
	case notes && !facts:
		// A note is what an agent wrote down ITSELF: no provenance, and not a chunk
		// body. Both halves are load-bearing — prose has no provenance either, so
		// provenance alone would return document text as notes.
		f.ExcludeKeyPrefix = DocumentChunkKeyPrefix
		f.Provenance = store.ProvenanceAbsent
	case memory && !docs:
		// facts + notes — everything EXCEPT prose, and the default for recall.
		if FactsAreChunkHomed {
			// Not expressible by excluding the chunk namespace once the facts half
			// lives inside it; what is ruled out is the document CLASS.
			f.ExcludeDocumentPrefix = DocumentChunkKeyPrefix
		} else {
			// While a fact is dual-written, excluding the namespace rules out prose
			// AND the duplicate half of every fact, which is what this needs.
			f.ExcludeKeyPrefix = DocumentChunkKeyPrefix
		}
	}
	// docs && facts && notes → everything; the zero filter already says that.
	return f, nil
}

// FactsAreChunkHomed reports whether a fact's HOME has moved to the chunk plane.
//
// It is false while a fact is written to BOTH planes — its k/v
// `memory/<class>/<slug>` row and its `doc.chunk:<hex>` body — which is the state
// until the collapse deletes the k/v row. Both carry an origin, so a
// provenance-only predicate matches both and one fact comes back TWICE. Measured
// against real Postgres: `sources=facts` and the `facts+notes` recall default each
// returned 2 hits for a single fact, which halves the effective top_k.
//
// It is a constant rather than a config knob deliberately. Which plane holds a
// fact is a property of the deployed schema, not an operator preference, and an
// operator who set it early would silently lose every fact that had not been
// mirrored yet. Flipping it is a one-line change that belongs in the same commit as
// the migration that deletes the k/v rows, and the selectors above are written so
// that flip is all it takes.
const FactsAreChunkHomed = true

// Class labels a result row so a caller can tell what it got (RFC BW §4b).
func Class(e store.MemorySearchEntry) store.MemoryRowClass {
	return store.ClassifyMemoryRow(e.Key, e.Origin, DocumentChunkKeyPrefix)
}

// SearchResult is the ranked output of Backend.Search. Entries are
// already trimmed to TopK and carry their cosine Score. RankScores is
// index-aligned with Entries (the hybrid score each result was ordered
// by) — the backend computes it with the SAME `now` it ranked with, so
// the rendered rank_score always matches the ordering. QueryEmbeddingDim
// is the dimension of the embedded query (rendered as query_embedding_dim).
// Truncated reports that the cosine pool had more matches than TopK.
// RankNote is non-empty when a reserved (source/frequency) weight was set
// — carries MR-1's surfaced note so the tool renders it unchanged.
// DedupDropped is the number of near-duplicate entries the MR-5 dedup pass
// dropped (mode=drop/merge) or flagged (mode=keep) out of the post-rank,
// pre-trim candidate set. It is 0 when dedup is disabled.
type SearchResult struct {
	// TimeFilter is what the RFC CL observed-time predicate did, present only when
	// the query carried one. Nil means no window was asked for — distinct from a
	// window that matched nothing, which reports zero counts.
	TimeFilter *TimeFilterReport

	Entries           []store.MemorySearchEntry
	RankScores        []float64
	QueryEmbeddingDim int
	Truncated         bool
	RankNote          string

	// SourcesApplied reports that the backend actually honoured SearchQuery.Sources
	// (RFC BW phase 3).
	//
	// FALSE IS THE ZERO VALUE ON PURPOSE. A backend that ignores the selector — an
	// external memory-layer service with its own namespaces — must not be able to do
	// so silently, because the caller would then trust a label the result does not
	// deserve: it asked for facts and is reading document prose. Defaulting to false
	// means the honest answer is what you get for free, and honouring the selector is
	// the thing you have to declare.
	SourcesApplied bool
	DedupDropped   int

	// Rerank is what the requested rerank did; nil when none was requested, or
	// when the backend does not rerank at all (the tool reports that as its own
	// reason rather than as silence).
	Rerank *RerankReport

	// MatchedUnits is index-aligned with Entries: for a chunk found through one of
	// its derived search units, the unit that found it; nil for an entry found
	// directly. Nil (the whole slice) when no unit matched anything.
	MatchedUnits []*MatchedUnit

	// Scopes is index-aligned with Entries when the query carried a Documents
	// leg: the scope each entry was found in. Nil for a single-scope search.
	Scopes []store.MemoryScope

	// QueryVector is the embedded query, for a caller that places it on a map of
	// the same vectors (Document op=search with_projection). Only a backend that
	// embeds in-process has it; nil otherwise. Never serialized.
	QueryVector []float32
}
