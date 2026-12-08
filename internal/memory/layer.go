package memory

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// MemoryLayer is the OPTIONAL capability for LLM-extract memory products
// (mem0, Zep-style) — RFC K. It is a DIFFERENT paradigm
// from Backend: conversation messages go in, the backend (optionally) runs
// an LLM to extract/reconcile durable facts, and recall is a
// natural-language semantic search returning those facts.
//
// It deliberately has NO key-addressed Get/Set: identity is server-assigned
// (a UUID, not a caller key) and fidelity is not guaranteed — in `infer`
// mode the server may rewrite, merge, or delete facts. That is the whole
// value of a memory layer, and the reason it cannot satisfy Backend's
// faithful KV contract. The two interfaces are intentionally disjoint; a
// backend implements Backend, MemoryLayer, or both.
//
// The Memory tool routes its `add` / `recall` ops here. When the resolved
// backend does not implement MemoryLayer, the tool refuses with
// *store.MemoryError{Code: "capability_unsupported"} — the same fail-closed
// posture as the existing vector_unsupported / embedder_not_configured
// refusals, never a panic or a silent no-op.
type MemoryLayer interface {
	// Add ingests conversation messages under (scope, scopeID). The backend
	// MAY run an LLM to extract/reconcile durable facts (ADD/UPDATE/DELETE/
	// NOOP against existing memories) when opts.Infer is set, or store them
	// verbatim when it is not. Ingestion is often ASYNCHRONOUS (the server
	// returns before extraction completes): AddResult.Status reports whether
	// the work is done (AddDone) or still pending (AddPending, with an
	// EventID the operator can correlate). A synchronous backend returns
	// AddDone. Read-after-write is NOT guaranteed for a pending add.
	Add(ctx context.Context, scope store.MemoryScope, scopeID string, msgs []LayerMessage, opts AddOptions) (AddResult, error)

	// Recall runs a natural-language semantic search over the extracted
	// facts under (scope, scopeID). Distinct from Backend.Search: results are
	// derived facts with server-assigned IDs, not caller-keyed entries, and
	// carry a 0..1 relevance score.
	Recall(ctx context.Context, scope store.MemoryScope, scopeID string, q RecallQuery) (RecallResult, error)
}

// Capabilities lets the Memory tool probe a backend ONCE at op-routing time
// and decide what to offer, instead of re-asserting types on every call. A
// backend advertises it via the optional Capable interface below.
//
//   - KV:           satisfies the flat Backend contract faithfully
//     (Get/Set round-trip, caller keys).
//   - VectorSearch: Backend.Search works (not vector_unsupported).
//   - Stats:        Backend.Stats returns real per-(provider,model) rows.
//   - MemoryLayer:  implements MemoryLayer (the add/recall paradigm).
type Capabilities struct {
	KV           bool
	VectorSearch bool
	Stats        bool
	MemoryLayer  bool
}

// Capable is OPTIONAL. A backend that does NOT implement it is assumed to be
// a full flat Backend (KV + VectorSearch + Stats, no MemoryLayer) — the
// zero-config default, so the in-process backend needs no change. A backend
// that implements MemoryLayer (or that declines part of the flat contract)
// SHOULD implement Capable so the tool can route + degrade correctly.
type Capable interface {
	Capabilities() Capabilities
}

// CapabilitiesOf returns a backend's advertised capabilities. A backend that
// implements Capable reports them directly; otherwise the conservative
// default for a plain Backend is assumed (KV + VectorSearch + Stats, no
// MemoryLayer) — matching the pre-RFC-K behavior of every existing backend.
func CapabilitiesOf(b Backend) Capabilities {
	if c, ok := b.(Capable); ok {
		return c.Capabilities()
	}
	caps := Capabilities{KV: true, VectorSearch: true, Stats: true}
	// A backend may implement MemoryLayer without bothering with Capable;
	// detect that too so add/recall route correctly regardless.
	if _, ok := b.(MemoryLayer); ok {
		caps.MemoryLayer = true
	}
	return caps
}

// AsMemoryLayer returns the backend as a MemoryLayer when it implements the
// capability, or (nil, false) when it does not. The tool uses this to route
// add/recall and to produce the capability_unsupported refusal when false.
func AsMemoryLayer(b Backend) (MemoryLayer, bool) {
	ml, ok := b.(MemoryLayer)
	return ml, ok
}

// LayerMessage is one conversation turn handed to MemoryLayer.Add.
type LayerMessage struct {
	Role    string `json:"role"` // "user" | "assistant" | "system"
	Content string `json:"content"`
}

// AddStatus reports whether a MemoryLayer.Add ingestion has completed.
type AddStatus int

const (
	// AddPending — the backend accepted the messages but extraction/indexing
	// is still running (async). EventID, when set, is the correlation handle.
	AddPending AddStatus = iota
	// AddDone — the ingestion completed synchronously (or was already
	// reconciled).
	AddDone
)

// String renders the status for tool output.
func (s AddStatus) String() string {
	switch s {
	case AddDone:
		return "done"
	default:
		return "pending"
	}
}

// AddOptions carries the write-side knobs for MemoryLayer.Add.
type AddOptions struct {
	// Infer requests server-side LLM fact extraction (the layer paradigm).
	// When false the backend stores messages verbatim with no extraction.
	// Memory-layer backends default this to true; the tool surfaces it so an
	// operator can opt into raw storage.
	Infer bool
	// Metadata is opaque key/value context attached to the ingestion (e.g.
	// loomcycle scope/scopeID hints, a source tag). Backends that support
	// metadata filtering on recall persist it.
	Metadata map[string]string
}

// AddResult is the outcome of MemoryLayer.Add.
type AddResult struct {
	Status  AddStatus
	EventID string // poll/correlation handle for async backends (e.g. mem0 event_id)
}

// RecallQuery is the input to MemoryLayer.Recall.
type RecallQuery struct {
	Query     string
	TopK      int
	Threshold float64 // 0..1 relevance floor; 0 = backend default

	// Sources narrows which kinds of remembered thing may be recalled (RFC BW).
	// EMPTY MEANS FACTS ONLY, which is the one place in this package where empty is
	// not "unrestricted": recall answers "what have I learned", and Document prose
	// sharing the memory keyspace is not something the agent learned. A caller that
	// wants both passes both explicitly.
	Sources []Source

	// When bounds the rows' OBSERVED time (RFC CL); zero constrains nothing.
	When ObservedWindow

	// Rerank is the agent's opt-in listwise rerank, as on SearchQuery. It runs only
	// when the recall can return documents.
	Rerank RerankOptions

	// NoUnits ignores Document derived search units, as on SearchQuery.
	NoUnits bool

	// IDs / ExcludeIDs are a resolved document filter, as on SearchQuery. Only
	// meaningful when Sources admits documents; empty constrains nothing.
	IDs        []string
	ExcludeIDs []string

	// Documents is a documents leg in another scope, as on SearchQuery. It reads
	// only: recall never writes what the leg finds anywhere.
	Documents *DocumentsLeg

	// Withhold is the caller's row filter, as on SearchQuery.
	Withhold WithholdFunc
}

// RecallFact is one extracted fact returned by Recall. ID is server-assigned
// (a UUID, NOT a caller key) — it is opaque to loomcycle and only meaningful
// to the backend.
type RecallFact struct {
	ID     string  `json:"id"`
	Memory string  `json:"memory"`
	Score  float64 `json:"score"`

	// Kind is the row's class — "fact" (a consolidator distilled it), "note" (an
	// agent wrote it directly) or "document" (Document chunk prose). The Memory
	// tool's own input schema has always promised that "each result carries a
	// matching kind", and for `search` it does; recall rendered no kind at all, so
	// a caller could not tell a distilled fact from a raw note it had jotted down
	// — while the surrounding array called every one of them a fact.
	//
	// EMPTY MEANS UNKNOWN, NOT "fact". Only a backend that classifies its own rows
	// can fill this in; a remote memory layer returning opaque server-side ids
	// cannot, and the tool omits the field rather than assert a class it does not
	// know. Guessing here would recreate the exact defect this closes.
	Kind store.MemoryRowClass `json:"kind,omitempty"`

	Metadata map[string]string `json:"metadata,omitempty"`

	// MatchedUnit is the derived search unit that found this chunk, when one did.
	MatchedUnit *MatchedUnit `json:"matched_unit,omitempty"`

	// Scope is the scope the fact was found in; set only when the query carried
	// a Documents leg.
	Scope store.MemoryScope `json:"scope,omitempty"`
}

// RecallResult is the ranked output of Recall, trimmed to the query's TopK by
// the backend.
type RecallResult struct {
	// TimeFilter is what the observed-time predicate did; nil when none was asked
	// for. Distinct from a window that matched nothing, which reports zero counts.
	TimeFilter *TimeFilterReport

	Facts []RecallFact

	// SourcesApplied mirrors SearchResult.SourcesApplied — false unless the backend
	// declares it honoured the source selector (RFC BW phase 3). Recall is where this
	// matters most: its default EXCLUDES documents, so a backend that ignored the
	// selector would return exactly the prose the default exists to keep out.
	SourcesApplied bool

	// Rerank mirrors SearchResult.Rerank.
	Rerank *RerankReport
}
