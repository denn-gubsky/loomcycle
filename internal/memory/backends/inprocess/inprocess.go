// Package inprocess is the default memory.Backend: it serves the Memory
// tool's data operations from a store.Store (sqlite-vec / Postgres) plus
// loomcycle's in-process Embedder. It is the unconditional fallback when
// no other backend (an MR-3 MemoryBackendDef) is configured, and
// it is behaviorally identical to the pre-MR-2 direct-store path — the
// embed-on-search and embed-on-write logic moved here verbatim from the
// Memory tool's execSearch / execSet.
package inprocess

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	memory "github.com/denn-gubsky/loomcycle/internal/memory"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// runTenant is the RFC BL isolation axis for base memory: the run's authoritative
// tenant, sourced from the ctx-carried RunIdentity (server-supplied, never model
// input). The memory.Backend interface deliberately takes no tenantID param —
// the base k/v ops key on (scope, scopeID) — so the impl pulls it from ctx here,
// deriving the tenant from the authoritative run identity, never tool input. An
// empty tenant ("" — open mode / legacy) is the shared/legacy partition.
func runTenant(ctx context.Context) string { return runident.From(ctx).TenantID }

// Backend implements memory.Backend over a store.Store + Embedder.
//
// The embedder is read at call time (not cached at construction) so a
// late-bound embedder works: main.go constructs this after both the store
// and the embedder are known, but a nil embedder at construction is fine —
// the vector ops refuse with the same typed errors as before.
type Backend struct {
	store    store.Store
	embedder providers.Embedder
	// accessFlusher, when set, records a +1 access for each entry a search
	// returns (RFC BL hybrid retrieval, OQ #4). nil in tests and when the
	// server didn't wire it — searches then simply skip access tracking.
	accessFlusher *memory.AccessFlusher
	// reranker serves an agent's opt-in rerank (memory.reranker). nil when the
	// operator declared none: a requested rerank then reports not_configured.
	reranker memory.Ranker
	// rerankSources is the operator's memory.reranker.sources: which kinds of memory
	// the rerank may reorder. Empty is memory.DefaultRerankSources (documents only).
	rerankSources []memory.Source
}

// New builds the in-process backend. Either argument may be nil at the
// moment of construction; a nil store makes every op fail like the
// pre-MR-2 nil-Store guard would, and a nil embedder makes the vector
// ops refuse with ErrEmbedderNotConfigured exactly as before.
func New(s store.Store, e providers.Embedder) *Backend {
	return &Backend{store: s, embedder: e}
}

// SetAccessFlusher wires the batched access-count flusher (RFC BL). Optional;
// when unset, Search does no access tracking. main wires exactly one flusher
// shared across the tool's default backend.
func (b *Backend) SetAccessFlusher(f *memory.AccessFlusher) { b.accessFlusher = f }

// SetReranker wires a listwise reranker model, asked through the measured prompt.
// Optional; unset, a search whose agent enabled the rerank keeps its own order and
// says why.
func (b *Backend) SetReranker(r memory.RerankModel) { b.reranker = memory.ListwiseRanker(r) }

// SetRanker wires the operator's reranker as a Ranker, whatever its kind.
func (b *Backend) SetRanker(r memory.Ranker) { b.reranker = r }

// SetRerankSources sets which kinds of memory the rerank may reorder (the operator's
// memory.reranker.sources). Unset, or empty, it is documents only.
func (b *Backend) SetRerankSources(s []memory.Source) { b.rerankSources = s }

// Get delegates to the store.
func (b *Backend) Get(ctx context.Context, scope store.MemoryScope, scopeID, key string) (store.MemoryEntry, error) {
	return b.store.MemoryGet(ctx, runTenant(ctx), scope, scopeID, key)
}

// Delete delegates to the store.
func (b *Backend) Delete(ctx context.Context, scope store.MemoryScope, scopeID, key string) (bool, error) {
	return b.store.MemoryDelete(ctx, runTenant(ctx), scope, scopeID, key)
}

// List delegates to the store.
func (b *Backend) List(ctx context.Context, scope store.MemoryScope, scopeID, prefix string, limit int) ([]store.MemoryEntry, bool, error) {
	return b.store.MemoryList(ctx, runTenant(ctx), scope, scopeID, prefix, limit)
}

// Stats delegates to the store.
func (b *Backend) Stats(ctx context.Context, scope store.MemoryScope) (store.MemoryEmbedStats, error) {
	return b.store.MemoryEmbedStats(ctx, runTenant(ctx), scope)
}

// Set writes the k/v row, then (when opts.Embed) embeds and stores the
// vector. Pre-flight refusals (no embedder / no vector support) are
// returned as typed *store.MemoryError BEFORE the k/v write so the tool
// renders the identical upfront-refusal message and no partial state
// lands. A transient embed failure AFTER the k/v write is non-fatal:
// SetResult.EmbedWarning carries it, Embedded stays false, the row stands.
//
// This is execSet's embed orchestration moved verbatim; the tool keeps
// only validation, quota, and rendering.
func (b *Backend) Set(ctx context.Context, scope store.MemoryScope, scopeID, key string, value json.RawMessage, opts memory.SetOptions) (memory.SetResult, error) {
	// v0.9.0 pre-flight: refuse upfront BEFORE writing the k/v row if the
	// configuration is permanently broken. Without this an agent calling
	// embed=true against a misconfigured loomcycle would silently build up
	// an unembedded corpus that never participates in search.
	if opts.Embed {
		if b.embedder == nil {
			return memory.SetResult{}, store.ErrEmbedderNotConfigured
		}
		if !b.store.SupportsVectors() {
			return memory.SetResult{}, store.ErrVectorUnsupported
		}
	}

	// One write for every shape: provenance and observed time ride the same upsert,
	// and both are zero-valued for a plain set, so a caller that uses neither is
	// byte-identical to before.
	if err := b.store.MemorySetTimed(ctx, runTenant(ctx), scope, scopeID, key, value, opts.TTL, opts.Provenance,
		store.MemoryTimes{ObservedAt: opts.ObservedAt, ValidAt: opts.ValidAt, InvalidAt: opts.InvalidAt}); err != nil {
		return memory.SetResult{}, err
	}

	if !opts.Embed {
		return memory.SetResult{}, nil
	}

	// embed=true with a configured stack: try to write the embedding
	// alongside the k/v row. Transient failures here DO NOT roll back; we
	// surface a warning so the agent sees the partial-write outcome and
	// can re-embed via the admin endpoint.
	if err := b.persistEmbedding(ctx, scope, scopeID, key, value, opts.EmbedText); err != nil {
		return memory.SetResult{Embedded: false, EmbedWarning: err.Error()}, nil
	}
	return memory.SetResult{Embedded: true}, nil
}

// persistEmbedding embeds the supplied text (or the JSON-stringified
// value when embedText is empty) and writes the embedding row. Moved
// verbatim from the Memory tool; assumes the pre-flight config checks in
// Set already passed.
func (b *Backend) persistEmbedding(ctx context.Context, scope store.MemoryScope, scopeID, key string, value json.RawMessage, embedText string) error {
	text := embedText
	if text == "" {
		// Fall back to the JSON-stringified value. Useful for agents that
		// store small text snippets directly — they don't have to repeat
		// the text in both `value` and `embed_text`.
		text = string(value)
	}
	vecs, err := b.embedder.Embed(ctx, []string{text})
	if err != nil {
		return fmt.Errorf("embed: %w", err)
	}
	if len(vecs) != 1 {
		return fmt.Errorf("embed: got %d vectors, want 1", len(vecs))
	}
	emb := store.MemoryEmbedding{
		Provider:  b.embedder.Provider(),
		Model:     b.embedder.Model(),
		Dimension: len(vecs[0]),
		Vector:    vecs[0],
		EmbedText: text,
		CreatedAt: time.Now().UTC(),
	}
	return b.store.MemoryEmbedSet(ctx, runTenant(ctx), scope, scopeID, key, emb)
}

// Search embeds the query, retrieves a candidate pool, re-ranks (recency/
// frequency terms), dedups, trims to TopK, and computes the index-aligned rank
// scores. RFC BL made retrieval hybrid BY DEFAULT wherever it can contribute:
// when the store has a full-text index the vector pool is fused with the
// keyword pool via RRF so a lexical-only match can surface. A pure-semantic
// search with dedup off against a store WITHOUT full-text (e.g. sqlite-vec, or
// Postgres without pgvector) takes the cheap pure-vector path instead — one
// cosine call, no keyword round-trip, raw cosine ordering unchanged.
func (b *Backend) Search(ctx context.Context, scope store.MemoryScope, scopeID string, q memory.SearchQuery, rank memory.RankConfig, dedup memory.DedupConfig) (memory.SearchResult, error) {
	if !b.store.SupportsVectors() {
		return memory.SearchResult{}, store.ErrVectorUnsupported
	}
	if b.embedder == nil {
		return memory.SearchResult{}, store.ErrEmbedderNotConfigured
	}

	// RFC BL PR6: one loomcycle.memory.search span per retrieval — the span
	// duration is the retrieval latency (the loomcycle.memory.search.latency
	// histogram derives from it downstream), and it carries the mode + dead-link
	// counts set at the end. Opened AFTER the two pre-flight refusals so the
	// latency series measures real retrieval, not an instantaneous config error.
	// No-op-safe: a no-op tracer when OTEL is unconfigured.
	ctx, span := lcotel.RecordMemorySearch(ctx, "inprocess")
	defer span.End()

	topK := q.TopK

	// Embed the query text, in the embedder's query mode when it has one.
	// Failures here are the embedder's problem — surface them directly so
	// operators see exactly what went wrong.
	vecs, err := providers.EmbedQuery(ctx, b.embedder, []string{q.QueryText})
	if err != nil {
		err = fmt.Errorf("embed query: %w", err)
		lcotel.SetSpanError(span, err)
		return memory.SearchResult{}, err
	}
	if len(vecs) != 1 {
		err = fmt.Errorf("embed query: got %d vectors, want 1", len(vecs))
		lcotel.SetSpanError(span, err)
		return memory.SearchResult{}, err
	}
	queryVec := vecs[0]

	tenant := runTenant(ctx)

	// Hybrid (over-fetch + full-text leg + RRF) is the RFC BL default whenever
	// it can contribute: the store HAS a full-text index, OR the caller's rank/
	// dedup needs the deeper pool anyway (a non-pure-semantic rank re-scores
	// rows below top_k; dedup must back-fill a collapsed cluster). Only a
	// pure-semantic search with dedup off against a store WITHOUT full-text
	// gains nothing from the keyword round-trip — take the cheap pure-vector
	// path there (this restores the pre-PR2 zero-cost path for those backends).
	//
	// Gated on SupportsFullText, NOT SupportsVectors: SupportsVectors is a
	// prerequisite already checked above, so it cannot distinguish a
	// vector-capable store that lacks a full-text index (e.g. a future
	// sqlite-vec build) — SupportsFullText is the precise capability.
	// TODO(RFC BL): per-call/opsconfig hybrid opt-out if operators want it.
	// Resolve the source selector BEFORE either leg: an unsupported combination must
	// refuse without having run a query, and both legs must be given the SAME
	// predicate — RRF fuses them, so filtering one filters nothing.
	filter, ferr := q.Filter()
	if ferr != nil {
		lcotel.SetSpanError(span, ferr)
		return memory.SearchResult{}, ferr
	}
	lcotel.SetMemorySearchFilterIDs(span, len(filter.IDs), len(filter.ExcludeIDs))
	// A documents leg in another scope is the same search over that scope's
	// document prose: its own filter (documents only, its own id lists), the same
	// query vector — the query is embedded once — and the same store legs, fused
	// into the one pool below exactly as this scope's legs are.
	var leg *memory.DocumentsLeg
	var legQ memory.SearchQuery
	var legFilter store.MemorySearchFilter
	if q.Documents != nil {
		leg, legQ = q.Documents, q.Documents.Query(q)
		if legFilter, ferr = legQ.Filter(); ferr != nil {
			lcotel.SetSpanError(span, ferr)
			return memory.SearchResult{}, ferr
		}
	}

	// A rerank that will run needs the deep pool too: the cheap path fetches
	// top_k+1 rows, and a rerank shown only those can promote nothing from below
	// top_k. Only one that WILL run — a requested rerank this server cannot serve,
	// or one on a search that can return none of the kinds of memory the operator lets
	// it reorder, is reported and skipped, and must leave the search exactly as it was
	// (the same pool, the same rank_score scale).
	willRerank := q.Rerank.Enabled && b.reranker != nil && q.RerankAllowed(b.rerankSources)
	hybrid := b.store.SupportsFullText() || !rank.IsPureSemantic() || dedup.Enabled || willRerank

	var fetch int
	if hybrid {
		// Over-fetch both legs. RRF can promote a deeper vector row a lexical
		// match co-ranks, and dedup collapsing a near-duplicate cluster must
		// back-fill from below top_k. The pool is bounded by the store's
		// defensive cap (<=51); the rows beyond top_k also probe truncation.
		fetch = topK * 4
		// The rerank shows the model its first `candidates` rows, so the pool must
		// hold that many whatever top_k is — at top_k 5 the over-fetch alone is 20,
		// at top_k 2 it would be 8.
		if n := q.Rerank.EffectiveCandidates(b.reranker); willRerank && n > fetch {
			fetch = n
		}
	} else {
		// Cheap pure-vector path: a cosine call with a +1 truncation probe, no
		// keyword round-trip.
		fetch = topK + 1
	}
	if fetch > legWindowMax {
		fetch = legWindowMax
	}

	lists, docLists, lerr := b.candidateLists(ctx, tenant, scope, scopeID, q, filter, leg, legQ, legFilter, queryVec, fetch, hybrid)
	if lerr != nil {
		lcotel.SetSpanError(span, lerr)
		return memory.SearchResult{}, lerr
	}
	// at names the scope a pooled row came from; without a leg every row is this
	// scope's.
	at := func(string) (store.MemoryScope, string) { return scope, scopeID }
	if leg != nil {
		var legChunks map[string]bool
		docLists, legChunks = separateLeg(lists, docLists)
		lists = append(lists, docLists...)
		at = func(key string) (store.MemoryScope, string) {
			if id, ok := docChunkID(key); ok && legChunks[id] {
				return leg.Scope, leg.ScopeID
			}
			return scope, scopeID
		}
	}

	var pool []store.MemorySearchEntry
	if hybrid {
		// Fuse by RRF: SemanticScore := the fused rank (the ranker's semantic
		// input); Score stays each row's raw cosine. With an empty full-text
		// leg the union is the vector list and its order is preserved.
		pool = memory.FuseRRFMany(memory.RRFDefaultK, lists...)
	} else {
		// The semantic signal IS the raw cosine, so mirror Score into
		// SemanticScore (the ranker reads that) and leave Score untouched for the
		// tool to render. Several lists (the unit leg, a documents leg) are all
		// cosine-ordered, so they merge by cosine too.
		pool = lists[0]
		if len(lists) > 1 {
			for _, l := range lists[1:] {
				pool = append(pool, l...)
			}
			sort.SliceStable(pool, func(i, j int) bool { return pool[i].Score > pool[j].Score })
			if len(pool) > fetch {
				pool = pool[:fetch]
			}
		}
		for i := range pool {
			pool[i].SemanticScore = pool[i].Score
		}
	}

	// truncated: more distinct rows matched than the caller's top_k, computed
	// before the trim.
	truncated := len(pool) > topK

	// Re-rank (recency/frequency layer on top of the semantic signal), then
	// dedup on the full pool BEFORE the trim (RFC I Decision 2) so collapsing a
	// duplicate cluster can promote a distinct entry into the top_k. rank
	// scores use the SAME `now` as the ranking so the rendered score matches.
	// RFC CL — count the pool against the window, then DEMOTE undated rows in
	// `prefer` mode. Both happen before the trim: the counts must describe what the
	// ranker actually saw, and a demotion applied after the trim would reorder rows
	// that had already lost their place.
	var timeReport *memory.TimeFilterReport
	if q.When.Active() {
		rep := memory.TimeFilterReport{
			Mode: q.When.Missing, SlackSeconds: int64(q.When.Slack / time.Second),
		}
		if rep.Mode == memory.MissingOff {
			rep.Mode = memory.MissingPrefer
		}
		for _, e := range pool {
			switch {
			case e.ObservedAt.IsZero():
				rep.Untimed++
			case q.When.InWindow(e.ObservedAt):
				rep.InWindow++
			default:
				rep.OutOfWindow++
			}
		}
		timeReport = &rep
	}

	now := time.Now()
	ranked := memory.RankCandidates(pool, rank, now)
	if q.When.Active() && q.When.Missing != memory.MissingRequire {
		ranked = demoteUndated(ranked, q.When)
	}
	// Units resolve to their chunks here — after ranking, so a chunk takes the best
	// rank of itself and its units; before dedup, the rerank and the trim, so all
	// three see chunks and a unit never takes a slot of its own.
	ranked, matched := memory.ResolveUnits(ranked, b.chunkBody(ctx, tenant, at))
	if matched != nil {
		// Truncation counts distinct results, and a chunk's units are not results.
		truncated = len(ranked) > topK
	}
	deduped, dropped := memory.DedupResults(ranked, dedup)
	// The rerank runs on the fused, ranked, deduplicated pool, BEFORE the trim:
	// its whole value is promoting a candidate from below top_k, and after the
	// trim there is nothing below top_k left to promote.
	var rerankReport *memory.RerankReport
	if q.Rerank.Enabled {
		var rep memory.RerankReport
		deduped, rep = b.rerankPool(ctx, tenant, at, q, deduped)
		rerankReport = &rep
	}
	if len(deduped) > topK {
		deduped = deduped[:topK]
	}

	// RFC BL §2.10 read-time dead-link guard: drop any surviving hit whose
	// backing resource no longer resolves, BEFORE scoring/access-recording so a
	// dead link is never scored, never access-bumped, never returned. Runs only
	// over the trimmed top-k, so it is cheap and no-ops when everything resolves
	// (the common case — the vector population FK-cascades in P1).
	deduped, deadDropped := dropDeadLinks(deduped)

	rankScores := memory.ScoreAll(deduped, rank, now)

	// Record a +1 access for the returned entries (batched, off the hot path
	// — the flusher writes them later). Only when wired; access tracking is
	// main-store memory only.
	if b.accessFlusher != nil {
		accessed := now.UTC()
		for i := range deduped {
			s, sid := at(deduped[i].Key)
			b.accessFlusher.Record(tenant, s, sid, deduped[i].Key, accessed)
		}
	}

	mode := "vector"
	if hybrid {
		mode = "hybrid"
	}
	lcotel.SetMemorySearchResult(span, mode, topK, deadDropped)

	out := memory.SearchResult{
		TimeFilter:        timeReport,
		Entries:           deduped,
		RankScores:        rankScores,
		QueryEmbeddingDim: len(queryVec),
		QueryVector:       queryVec,
		Truncated:         truncated,
		DedupDropped:      dropped,
		// This backend renders the selector into SQL (see SearchQuery.Filter), so it
		// can declare that it was honoured. A backend that cannot must leave this
		// false rather than let a caller trust a label it did not earn.
		SourcesApplied: true,
		Rerank:         rerankReport,
		MatchedUnits:   alignMatched(deduped, matched),
	}
	if rank.SourceReserved() {
		out.RankNote = "source_weight is reserved and contributes 0 until source-score tracking ships"
	}
	if leg != nil {
		out.Scopes = make([]store.MemoryScope, len(deduped))
		for i := range deduped {
			out.Scopes[i], _ = at(deduped[i].Key)
		}
	}
	return out, nil
}

// legWindowMax is the widest window a store leg answers: MemoryEmbedSearch
// clamps its limit here (51, so the tool's top_k 50 has its +1 truncation probe).
const legWindowMax = 51

// candidateLists runs a search's store legs, this scope's and a documents leg's
// in another scope, each list at most fetch rows best-first.
//
// With q.Withhold set, the caller's withheld rows leave EACH LIST before the
// lists are fused or merged, so every rank, and every score, count and
// truncation built on ranks, is taken over rows the caller may see: the search
// answers what it would over the corpus without those rows. Withholding after
// the fusion is not enough — a row's fused score counts the rows above it on
// each leg, so a hidden row would still lower a visible one's score.
//
// A list that lost rows and filled its window is short of what the smaller
// corpus would give, so the legs are asked again, ONCE, at the store's widest
// window, and every list is cut back to fetch. That bounds the cost to one extra
// round of leg queries of at most legWindowMax rows each, paid only by a search
// whose window held a withheld row. It also bounds the exactness: a leg with more
// than legWindowMax-fetch withheld rows among its first legWindowMax comes back
// shorter than over the smaller corpus (with fetch already legWindowMax, any
// withheld row in a full window does). A search without Withhold runs the legs
// once at fetch, as it always has.
func (b *Backend) candidateLists(ctx context.Context, tenant string, scope store.MemoryScope, scopeID string,
	q memory.SearchQuery, filter store.MemorySearchFilter, leg *memory.DocumentsLeg, legQ memory.SearchQuery,
	legFilter store.MemorySearchFilter, queryVec []float32, fetch int, hybrid bool) (lists, docLists [][]store.MemorySearchEntry, err error) {
	window := fetch
	for {
		if lists, err = b.legLists(ctx, tenant, scope, scopeID, q, filter, queryVec, window, hybrid); err != nil {
			return nil, nil, err
		}
		if leg != nil {
			if docLists, err = b.legLists(ctx, tenant, leg.Scope, leg.ScopeID, legQ, legFilter, queryVec, window, hybrid); err != nil {
				return nil, nil, err
			}
		}
		if q.Withhold == nil {
			return lists, docLists, nil
		}
		var short, legShort bool
		if lists, short, err = withholdLists(ctx, q.Withhold, scope, scopeID, lists, window, fetch); err != nil {
			return nil, nil, fmt.Errorf("withhold: %w", err)
		}
		if leg != nil {
			if docLists, legShort, err = withholdLists(ctx, q.Withhold, leg.Scope, leg.ScopeID, docLists, window, fetch); err != nil {
				return nil, nil, fmt.Errorf("withhold: %w", err)
			}
		}
		if (!short && !legShort) || window >= legWindowMax {
			return lists, docLists, nil
		}
		window = legWindowMax
	}
}

// withholdLists asks withhold once over the keys of one scope's lists and returns
// each list without the rows it named, in order, cut to fetch. short reports a
// list that came back full (window rows, so the store holds more) but kept fewer
// than fetch.
func withholdLists(ctx context.Context, withhold memory.WithholdFunc, scope store.MemoryScope, scopeID string,
	lists [][]store.MemorySearchEntry, window, fetch int) (out [][]store.MemorySearchEntry, short bool, err error) {
	seen := map[string]bool{}
	var keys []string
	for _, l := range lists {
		for _, e := range l {
			if !seen[e.Key] {
				seen[e.Key] = true
				keys = append(keys, e.Key)
			}
		}
	}
	var withheld map[string]bool
	if len(keys) > 0 {
		if withheld, err = withhold(ctx, scope, scopeID, keys); err != nil {
			return nil, false, err
		}
	}
	out = make([][]store.MemorySearchEntry, len(lists))
	for i, l := range lists {
		kept := make([]store.MemorySearchEntry, 0, len(l))
		for _, e := range l {
			if !withheld[e.Key] {
				kept = append(kept, e)
			}
		}
		if len(l) >= window && len(kept) < fetch {
			short = true
		}
		if len(kept) > fetch {
			kept = kept[:fetch]
		}
		out[i] = kept
	}
	return out, short, nil
}

// dropDeadLinks is the RFC BL §2.10 read-time dead-link floor for the memory
// tier: it removes ranked hits whose backing resource no longer resolves and
// reports how many were dropped. A hit whose backing k/v body is gone comes
// back with an empty Value (the embedding outlived its base row — e.g. a
// doc.chunk:<id> body that was removed); that is the dead link. In P1 the
// vector population FK-cascades with its body, so this no-ops for a consistent
// store — it is the cheap, correct safety net for the doc-memory / entity tiers
// as they grow.
//
// The cleanup signal is bounded and never blocks the read path: dropped hits
// are counted (surfaced as the loomcycle.memory.deadlink.dropped span event by
// the caller) and logged, with NO unbounded map and NO store write on the read
// path. The authoritative sweep of orphaned index rows is deferred to RFC BL P2.
func dropDeadLinks(entries []store.MemorySearchEntry) ([]store.MemorySearchEntry, int) {
	dropped := 0
	kept := make([]store.MemorySearchEntry, 0, len(entries))
	for _, e := range entries {
		if len(e.Value) == 0 {
			dropped++
			// Debug-level: dead links are rare (a store-consistency window), so
			// this stays quiet in steady state. No secrets — key only.
			slog.Debug("memory.search: dropped dead-link hit (backing value no longer resolves)", "key", e.Key)
			continue
		}
		kept = append(kept, e)
	}
	return kept, dropped
}

// --- RFC BL P2: native MemoryLayer capability ---
//
// The in-process backend is a full KV + vector store, so it can serve the
// add/recall memory-layer paradigm natively — no remote service required.
// Before this the default backend refused add/recall with
// capability_unsupported; now the tool routes them here.

// Capabilities advertises the flat KV shape AND the memory-layer add/recall
// shape. Only MemoryLayer differs from the pre-RFC-K default that
// memory.CapabilitiesOf assumed for a plain Backend (KV + VectorSearch +
// Stats) — the in-process backend has always satisfied the other three, so
// this is the minimal-ripple flip that makes the Memory tool route add/recall
// here instead of refusing.
func (b *Backend) Capabilities() memory.Capabilities {
	return memory.Capabilities{KV: true, VectorSearch: true, Stats: true, MemoryLayer: true}
}

// pendingPayload is the opaque body an infer=true Add enqueues onto
// memory_pending. It carries enough to reconstruct the conversation turns when
// the consolidator (a later RFC BL P2 PR) drains and folds them, without a
// back-reference to the originating run.
// pendingPayload is an ALIAS, not a second declaration: the consolidator parses
// this shape, so one mismatch between two copies would fail silently (the pass
// reads a payload it cannot interpret and extracts nothing). Add's behaviour is
// unchanged — this is the same struct under the same name.
type pendingPayload = memory.PendingPayload

// Add ingests conversation messages under (scope, scopeID). The tenant is the
// run's authoritative tenant (ctx-carried RunIdentity, server-supplied — never
// model input), sourced via runTenant exactly like every other op; scope and
// scopeID are already server-resolved by the tool's resolveScope.
//
// infer=true (the default, the memory-layer paradigm) enqueues the raw messages
// onto the durable memory_pending queue for asynchronous consolidation: it
// returns AddPending with the queue-row id as the correlation handle, needs NO
// embedder/vector support (works on a bare sqlite backend), and does NOT
// guarantee read-after-write — recall may not see the extracted facts yet.
//
// infer=false stores the joined message contents verbatim as one k/v row
// (AddDone, the row key as the handle) and best-effort embeds it so recall can
// surface it immediately. A nil/unsupported embedder is NOT an error here — the
// row still lands, just without a vector (so it is not vector-recallable until
// the stack is configured and it is re-embedded).
func (b *Backend) Add(ctx context.Context, scope store.MemoryScope, scopeID string, msgs []memory.LayerMessage, opts memory.AddOptions) (memory.AddResult, error) {
	if len(msgs) == 0 {
		return memory.AddResult{}, fmt.Errorf("add: no messages to ingest")
	}
	tenant := runTenant(ctx)

	if opts.Infer {
		payload, err := json.Marshal(pendingPayload{Messages: msgs, Metadata: opts.Metadata})
		if err != nil {
			return memory.AddResult{}, fmt.Errorf("add: marshal pending payload: %w", err)
		}
		// MemoryPendingEnqueue mints an id when none is supplied but does not
		// return it, so mint it here to hand back as the correlation EventID.
		id := "pend_" + newRandHex()
		row := store.MemoryPendingRow{
			ID:       id,
			TenantID: tenant,
			Scope:    scope,
			ScopeID:  scopeID,
			Payload:  payload,
			// RFC BL P3: WHAT enqueued this, server-set. An agent reaching `add`
			// is by definition an explicit agent write; the compaction bridge
			// stamps its own value. Never a tool argument — origin is what a
			// consolidated fact's provenance is resolved FROM, so a forgeable one
			// would let an agent dictate how its own writes are labelled.
			Origin: store.PendingOriginAgentExplicit,
			// WHERE THE WORDS WERE SAID, so the fact distilled from this item can
			// be followed back to the turn it came from. It stayed empty while
			// RunIdentityValue carried no session id, and the cost was not
			// cosmetic: every fact from a queued item was unreachable from its
			// source, measured at 8 of 215 on a benchmark store — and those 8 came
			// from the harness's own agents rather than the corpus. Empty for an
			// off-run caller, which is honest: there is no conversation behind it.
			SourceSessionID: runident.From(ctx).SessionID,
			SourceRunID:     runident.RunID(ctx),
			CreatedAt:       time.Now().UTC(),
		}
		if err := b.store.MemoryPendingEnqueue(ctx, row); err != nil {
			return memory.AddResult{}, fmt.Errorf("add: enqueue pending: %w", err)
		}
		return memory.AddResult{Status: memory.AddPending, EventID: id}, nil
	}

	// infer=false — verbatim storage. Join the turns into one k/v row, embed
	// best-effort so recall can find it.
	contents := make([]string, 0, len(msgs))
	for _, m := range msgs {
		contents = append(contents, m.Content)
	}
	text := strings.Join(contents, "\n")
	value, err := json.Marshal(text) // store as a JSON string
	if err != nil {
		return memory.AddResult{}, fmt.Errorf("add: marshal verbatim value: %w", err)
	}
	key := "mem_" + newRandHex()
	if err := b.store.MemorySet(ctx, tenant, scope, scopeID, key, value, 0); err != nil {
		return memory.AddResult{}, fmt.Errorf("add: store verbatim: %w", err)
	}
	if b.embedder != nil && b.store.SupportsVectors() {
		if err := b.persistEmbedding(ctx, scope, scopeID, key, value, text); err != nil {
			// The k/v row stands; only the vector failed. Log and continue —
			// downgrading a transient embed error to a hard Add failure would
			// lose the memory the caller just handed us.
			slog.WarnContext(ctx, "memory.add: verbatim row stored but embed failed (recall won't surface it yet)", "key", key, "err", err)
		}
	}
	return memory.AddResult{Status: memory.AddDone, EventID: key}, nil
}

// Recall runs the backend's hybrid retrieval for the query and maps each hit
// onto the memory-layer fact shape: the k/v key is the fact id (opaque to the
// caller), the JSON-decoded value is the memory text, and the raw cosine is the
// score. A Threshold > 0 drops hits below the relevance floor.
//
// Recall requires the vector stack: on a store without vector support or with
// no embedder configured it PROPAGATES Search's ErrVectorUnsupported /
// ErrEmbedderNotConfigured rather than swallowing them into an empty result.
// Recall on such a deployment refuses honestly (the documented RFC BL P2
// behavior change — the default backend used to refuse add/recall outright).
func (b *Backend) Recall(ctx context.Context, scope store.MemoryScope, scopeID string, q memory.RecallQuery) (memory.RecallResult, error) {
	topK := q.TopK
	if topK <= 0 {
		topK = 10
	}
	// RECALL DEFAULTS TO THE AGENT'S OWN MEMORY, NOT DOCUMENTS (RFC BW §4a).
	//
	// RFC BU §6 already promised this — "recall deliberately does NOT reach documents"
	// — and it was true only because chunk bodies had no embeddings. RFC BU phases 1-2
	// embedded ~2,900 of them into the same per-scope vector plane, so the guarantee
	// became false without a line of this function changing. Measured afterwards: a
	// medication question returned seven document chunks in ten hits, with a
	// horizontal rule (0.477) outranking the fact holding the answer (0.434).
	//
	// A caller that genuinely wants both asks for both; `search` still spans
	// everything by default, because /v1/_memory/search exists to answer "where did I
	// record this" across both planes.
	sources := q.Sources
	if len(sources) == 0 {
		// FACTS **AND NOTES** — the agent's own memory, both halves. Documents stay
		// out, which is the whole point of the paragraph above.
		//
		// This used to be facts alone, which contradicted the op's own input schema
		// ("recall defaults to facts+notes") and silently hid every row an agent had
		// written with `set`: those carry no provenance, so ClassifyMemoryRow calls
		// them notes. A scope holding 419 such rows answered a bare recall with
		// nothing. The facts/notes split arrived after this default was written and
		// this line was never revisited — before the split, "facts" WAS the whole of
		// the agent's own memory.
		sources = []memory.Source{memory.SourceFacts, memory.SourceNotes}
	}
	res, err := b.Search(ctx, scope, scopeID,
		memory.SearchQuery{QueryText: q.Query, TopK: topK, Sources: sources, When: q.When, Rerank: q.Rerank, NoUnits: q.NoUnits,
			IDs: q.IDs, ExcludeIDs: q.ExcludeIDs, Documents: q.Documents, Withhold: q.Withhold},
		memory.DefaultRankConfig(), memory.DedupConfig{})
	if err != nil {
		return memory.RecallResult{}, err
	}
	facts := make([]memory.RecallFact, 0, len(res.Entries))
	for i, e := range res.Entries {
		if q.Threshold > 0 && e.Score < q.Threshold {
			continue
		}
		facts = append(facts, memory.RecallFact{
			ID:     e.Key,
			Memory: recallText(e.Value),
			Score:  e.Score,
			// Classified by the SAME function the source selector filtered on, so the
			// rendered kind cannot disagree with what `sources` admitted.
			Kind: memory.Class(e),
		})
		if i < len(res.MatchedUnits) && res.MatchedUnits[i] != nil {
			facts[len(facts)-1].MatchedUnit = res.MatchedUnits[i]
		}
		if i < len(res.Scopes) {
			facts[len(facts)-1].Scope = res.Scopes[i]
		}
	}
	if len(facts) > topK {
		facts = facts[:topK]
	}
	return memory.RecallResult{Facts: facts, SourcesApplied: true, TimeFilter: res.TimeFilter, Rerank: res.Rerank}, nil
}

// recallText renders a stored value as human text: a JSON string round-trips to
// its unquoted content (the infer=false verbatim path stores exactly that), and
// any other JSON is returned as its raw bytes.
func recallText(value json.RawMessage) string {
	var s string
	if err := json.Unmarshal(value, &s); err == nil {
		return s
	}
	return string(value)
}

// newRandHex returns 16 crypto-random bytes hex-encoded. Mirrors the store's
// own id idiom; on the practically-impossible crypto/rand failure it falls back
// to a timestamp so Add never panics (no new panic sites — CLAUDE.md).
func newRandHex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

var (
	_ memory.Backend     = (*Backend)(nil)
	_ memory.MemoryLayer = (*Backend)(nil)
	_ memory.Capable     = (*Backend)(nil)
)

// ScopeUsage reports the scope's live memory footprint EXCLUDING Document chunk
// bodies (RFC AK stores them in this same keyspace under a reserved prefix).
//
// It satisfies the optional capability the Memory tool's quota check probes for.
// The old check listed the scope with a 1000-key cap and treated truncation as a
// refusal — correct in spirit (undercounting would let a thousand-tiny-key agent
// slip the cap) but wrong here: a scope holding thousands of document chunks
// truncated before reaching the agent's own rows, so every write was refused with
// "more than 1000 keys" while the real memory footprint was a few kilobytes. That
// is not a hypothetical; it locked out a live deployment whose user scope held
// 2,998 chunk bodies against 38 facts.
//
// Documents ALWAYS write chunk bodies to the main store, never to a remote
// backend, which is why only this backend implements the capability — a remote
// backend's keyspace cannot contain them, so its List-based count is already
// right.
func (b *Backend) ScopeUsage(ctx context.Context, scope store.MemoryScope, scopeID string) (int, int, error) {
	// Derived search units too: they are written by an operator pass, often a
	// dozen per chunk, and an agent's quota is for what the agent stores.
	return b.store.MemoryScopeUsage(ctx, runTenant(ctx), scope, scopeID, memory.DocumentChunkKeyPrefix, memory.DocumentUnitKeyPrefix)
}

// demoteUndated is `prefer` mode: rows the window matched keep their rank order,
// and everything else — undated rows, and dated rows outside the window — follows
// behind in its existing order.
//
// A STABLE PARTITION, not a re-score. Folding time into the rank weights would make
// the returned rank_score disagree with the ordering, and would silently trade
// semantic relevance for date proximity at a ratio nobody chose. Partitioning says
// exactly what it does: if anything in the window matched, prefer it; otherwise the
// caller still gets the best semantic answer rather than an empty list.
func demoteUndated(rows []store.MemorySearchEntry, w memory.ObservedWindow) []store.MemorySearchEntry {
	if len(rows) < 2 {
		return rows
	}
	in := make([]store.MemorySearchEntry, 0, len(rows))
	rest := make([]store.MemorySearchEntry, 0, len(rows))
	for _, r := range rows {
		if w.InWindow(r.ObservedAt) {
			in = append(in, r)
		} else {
			rest = append(rest, r)
		}
	}
	return append(in, rest...)
}

// chunkBody fetches a chunk's body row, for a unit whose chunk did not rank on its
// own, in the scope the unit was found in. A missing body means the chunk is gone,
// and its unit must not surface.
func (b *Backend) chunkBody(ctx context.Context, tenant string, at func(string) (store.MemoryScope, string)) func(string) (store.MemorySearchEntry, bool) {
	return func(chunkID string) (store.MemorySearchEntry, bool) {
		key := memory.DocumentChunkKeyPrefix + chunkID
		scope, scopeID := at(key)
		row, err := b.store.MemoryGet(ctx, tenant, scope, scopeID, key)
		if err != nil {
			return store.MemorySearchEntry{}, false
		}
		return store.MemorySearchEntry{MemoryEntry: row}, true
	}
}

// alignMatched lays the matched units out index-aligned with the final entries —
// after the rerank reordered and the trim cut them. nil when nothing matched
// through a unit.
func alignMatched(entries []store.MemorySearchEntry, matched map[string]*memory.MatchedUnit) []*memory.MatchedUnit {
	if len(matched) == 0 {
		return nil
	}
	out := make([]*memory.MatchedUnit, len(entries))
	any := false
	for i, e := range entries {
		if m, ok := matched[e.Key]; ok {
			out[i], any = m, true
		}
	}
	if !any {
		return nil
	}
	return out
}

// legLists runs one scope's store legs for a search and returns their ranked
// lists, in the order the fusion takes them: vector, then full-text (hybrid
// only), then the derived-unit legs when the main legs cannot reach units.
// Errors pass through unwrapped — ErrDimensionMismatch / ErrVectorUnsupported are
// user-actionable and the tool's errors.Is checks match the backend-constructed
// *MemoryError.
func (b *Backend) legLists(ctx context.Context, tenant string, scope store.MemoryScope, scopeID string,
	q memory.SearchQuery, filter store.MemorySearchFilter, queryVec []float32, fetch int, hybrid bool) ([][]store.MemorySearchEntry, error) {
	vres, err := b.store.MemoryEmbedSearch(ctx, tenant, scope, scopeID, filter, queryVec, fetch)
	if err != nil {
		return nil, err
	}
	lists := [][]store.MemorySearchEntry{vres}
	if hybrid {
		// Full-text (keyword, ts_rank-ordered). (nil,nil) on a store without a
		// full-text index, so the fusion collapses to pure-vector.
		fres, err := b.store.MemoryFullTextSearch(ctx, tenant, scope, scopeID, filter, q.QueryText, fetch)
		if err != nil {
			return nil, err
		}
		lists = append(lists, fres)
	}
	// Derived search units: where the main legs cannot reach them (a
	// chunk-targeted search), a separate unit leg fetches them, fused with the rest.
	unitFilter, unitLeg := q.UnitLegFilter(filter)
	if !unitLeg {
		return lists, nil
	}
	uv, err := b.store.MemoryEmbedSearch(ctx, tenant, scope, scopeID, unitFilter, queryVec, fetch)
	if err != nil {
		return nil, err
	}
	lists = append(lists, uv)
	if hybrid {
		uf, err := b.store.MemoryFullTextSearch(ctx, tenant, scope, scopeID, unitFilter, q.QueryText, fetch)
		if err != nil {
			return nil, err
		}
		lists = append(lists, uf)
	}
	return lists, nil
}

// docChunkID is the chunk a document-namespace key belongs to: a chunk body's own
// id, or a derived unit's chunk.
func docChunkID(key string) (string, bool) {
	if id, ok := strings.CutPrefix(key, memory.DocumentChunkKeyPrefix); ok && id != "" {
		return id, true
	}
	return memory.UnitChunkID(key)
}

// separateLeg keeps a documents leg's rows apart from the primary scope's: it
// returns the leg's lists without any row whose chunk the primary lists already
// hold, and the set of chunks the leg contributes. Every later step (the unit
// bodies, the rerank text, the access count, the reported scope) finds a row's
// scope by its chunk, and the pool fuses rows by key — so one chunk id must
// belong to one scope. Chunk ids are random 128-bit values, so a clash does not
// occur in practice; if one ever did, the primary scope's row wins rather than
// two different rows being fused into one.
func separateLeg(primary, leg [][]store.MemorySearchEntry) ([][]store.MemorySearchEntry, map[string]bool) {
	taken := map[string]bool{}
	for _, l := range primary {
		for _, e := range l {
			if id, ok := docChunkID(e.Key); ok {
				taken[id] = true
			}
		}
	}
	chunks := map[string]bool{}
	out := make([][]store.MemorySearchEntry, len(leg))
	for i, l := range leg {
		kept := make([]store.MemorySearchEntry, 0, len(l))
		for _, e := range l {
			// A documents leg only ever holds document-namespace rows; anything
			// else would have no scope to be reported under, so it is not kept.
			id, ok := docChunkID(e.Key)
			if !ok || taken[id] {
				continue
			}
			chunks[id] = true
			kept = append(kept, e)
		}
		out[i] = kept
	}
	return out, chunks
}
