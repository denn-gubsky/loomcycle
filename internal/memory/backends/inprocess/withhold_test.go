package inprocess_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	memory "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/backends/inprocess"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A search with a Withhold predicate must answer exactly what an unrestricted
// search answers over the corpus with the withheld rows removed: the same keys,
// order, every score, counts and truncation. Anything else is an oracle — a fused
// rank_score below 2/60 says a hidden row outranked the hit, a short page or a
// false `truncated` says hidden rows took the slots.

const (
	whScope   = store.MemoryScopeUser
	whScopeID = "u1"
	whRows    = 40
)

// rankStore is the vector double with a full-text leg the test controls: ft
// names the rows the keyword leg matches, best first. It records each leg call's
// requested limit, so a test can tell what a search cost.
type rankStore struct {
	*vectorStore
	fts bool
	ft  []string

	mu    sync.Mutex
	calls []string // "vec:<limit>" / "ft:<limit>"
}

func (r *rankStore) SupportsFullText() bool { return r.fts }

func (r *rankStore) record(leg string, limit int) {
	r.mu.Lock()
	r.calls = append(r.calls, fmt.Sprintf("%s:%d", leg, limit))
	r.mu.Unlock()
}

func (r *rankStore) MemoryEmbedSearch(ctx context.Context, tenant string, scope store.MemoryScope, id string,
	f store.MemorySearchFilter, q []float32, topK int) ([]store.MemorySearchEntry, error) {
	r.record("vec", topK)
	return r.vectorStore.MemoryEmbedSearch(ctx, tenant, scope, id, f, q, topK)
}

func (r *rankStore) MemoryFullTextSearch(ctx context.Context, tenant string, scope store.MemoryScope, id string,
	f store.MemorySearchFilter, _ string, topK int) ([]store.MemorySearchEntry, error) {
	r.record("ft", topK)
	if !r.fts {
		return nil, nil
	}
	if topK > 51 {
		topK = 51
	}
	var out []store.MemorySearchEntry
	for _, key := range r.ft {
		if len(out) == topK {
			break
		}
		r.vectorStore.mu.Lock()
		emb, ok := r.vectorStore.embeds[vsKey(scope, id, key)]
		r.vectorStore.mu.Unlock()
		if !ok {
			continue
		}
		e, err := r.vectorStore.Store.MemoryGet(ctx, tenant, scope, id, key)
		if err != nil {
			continue
		}
		if f.Provenance == store.ProvenanceRequired {
			continue // the corpus holds notes and documents only
		}
		// A keyword-only hit keeps its own relevance value, as ts_rank's.
		out = append(out, store.MemorySearchEntry{MemoryEntry: e, Score: 0.25, Vector: emb.Vector})
	}
	return out, nil
}

// fixedEmbedder embeds every text to the query direction [1,0,0].
type fixedEmbedder struct{}

func (fixedEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, 0, 0}
	}
	return out, nil
}
func (fixedEmbedder) Provider() string { return "fixed" }
func (fixedEmbedder) Model() string    { return "fixed-001" }
func (fixedEmbedder) Dimension() int   { return 3 }

// reverseRanker reverses the candidates it is shown and records them.
type reverseRanker struct{ seen []string }

func (r *reverseRanker) Rank(_ context.Context, _ string, texts []string, _ int) ([]int, memory.RerankReport) {
	r.seen = append(r.seen, texts...)
	order := make([]int, len(texts))
	for i := range order {
		order[i] = len(texts) - 1 - i
	}
	return order, memory.RerankReport{Applied: true, Candidates: len(texts)}
}

// whKey is row i's key: a document chunk body for a search (every source), a
// plain note for a recall (whose default sources are facts and notes).
func whKey(prefix string, i int) string { return fmt.Sprintf("%sr%02d", prefix, i) }

// whFixture files whRows rows whose cosine to the query falls with i (angles
// 0.035 rad apart, so a 0.95 dedup folds a run of neighbours), every third one
// dated in October and every fifth in August. The keyword leg matches every
// third row, DEEPEST FIRST, so its order disagrees with the vector leg's and
// lifts rows the vector leg ranks low.
func whFixture(t *testing.T, prefix string, fts bool) (*inprocess.Backend, *rankStore) {
	t.Helper()
	s, cleanup := newStore(t)
	t.Cleanup(cleanup)
	rs := &rankStore{vectorStore: newVectorStore(s), fts: fts}
	ctx := context.Background()
	oct := time.Date(2023, 10, 4, 12, 0, 0, 0, time.UTC)
	aug := time.Date(2023, 8, 4, 12, 0, 0, 0, time.UTC)
	for i := 0; i < whRows; i++ {
		key := whKey(prefix, i)
		text := fmt.Sprintf("row %02d", i)
		raw, _ := json.Marshal(map[string]string{"body": text})
		var times store.MemoryTimes
		switch {
		case i%3 == 0:
			times.ObservedAt = oct
		case i%5 == 0:
			times.ObservedAt = aug
		}
		if err := s.MemorySetTimed(ctx, "", whScope, whScopeID, key, raw, 0, store.MemoryProvenance{}, times); err != nil {
			t.Fatal(err)
		}
		a := 0.035 * float64(i)
		if err := rs.MemoryEmbedSet(ctx, "", whScope, whScopeID, key, store.MemoryEmbedding{
			Provider: "fixed", Model: "fixed-001", Dimension: 3, EmbedText: text,
			Vector: []float32{float32(math.Cos(a)), float32(math.Sin(a)), 0},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := whRows - 1; i >= 0; i-- {
		if i%3 == 0 {
			rs.ft = append(rs.ft, whKey(prefix, i))
		}
	}
	return inprocess.New(rs, fixedEmbedder{}), rs
}

// remove deletes rows from the corpus: the body and its vector.
func (r *rankStore) remove(t *testing.T, keys map[string]bool) {
	t.Helper()
	for k := range keys {
		if _, err := r.vectorStore.Store.MemoryDelete(context.Background(), "", whScope, whScopeID, k); err != nil {
			t.Fatal(err)
		}
		r.vectorStore.mu.Lock()
		delete(r.vectorStore.embeds, vsKey(whScope, whScopeID, k))
		r.vectorStore.mu.Unlock()
	}
}

func withholdKeys(deny map[string]bool) memory.WithholdFunc {
	return func(_ context.Context, _ store.MemoryScope, _ string, keys []string) (map[string]bool, error) {
		out := map[string]bool{}
		for _, k := range keys {
			if deny[k] {
				out[k] = true
			}
		}
		return out, nil
	}
}

// denySets name the withheld rows by where they rank: high on both legs, on
// the vector leg only (not every third row, so never a keyword hit), and on the
// keyword leg only (every third row, deep in the vector order).
var denySets = map[string][]int{
	"both legs":    {0, 3, 6, 9},
	"vector only":  {1, 2, 4, 5},
	"keyword only": {39, 36, 33, 30},
}

func denyMap(prefix string, idx []int) map[string]bool {
	m := map[string]bool{}
	for _, i := range idx {
		m[whKey(prefix, i)] = true
	}
	return m
}

var october = memory.ObservedWindow{
	From:    time.Date(2023, 10, 3, 0, 0, 0, 0, time.UTC),
	To:      time.Date(2023, 10, 5, 0, 0, 0, 0, time.UTC),
	Missing: memory.MissingPrefer,
}

type whCase struct {
	name   string
	fts    bool
	topK   int
	rank   memory.RankConfig
	dedup  memory.DedupConfig
	rerank bool
	when   memory.ObservedWindow
}

func whCases() []whCase {
	merge := memory.DedupConfig{Enabled: true, Threshold: 0.95, Mode: "merge"}
	freq := memory.DefaultRankConfig()
	freq.FrequencyWeight = 0.01
	return []whCase{
		{name: "hybrid", fts: true, topK: 5, rank: memory.DefaultRankConfig()},
		{name: "hybrid dedup", fts: true, topK: 5, rank: memory.DefaultRankConfig(), dedup: merge},
		{name: "hybrid rerank", fts: true, topK: 5, rank: memory.DefaultRankConfig(), rerank: true},
		{name: "hybrid dedup rerank", fts: true, topK: 5, rank: memory.DefaultRankConfig(), dedup: merge, rerank: true},
		{name: "hybrid wide page", fts: true, topK: 12, rank: memory.DefaultRankConfig()},
		{name: "hybrid time window", fts: true, topK: 5, rank: memory.DefaultRankConfig(), when: october},
		{name: "vector only dedup", topK: 5, rank: memory.DefaultRankConfig(), dedup: merge},
		{name: "vector only rerank", topK: 5, rank: memory.DefaultRankConfig(), rerank: true},
		{name: "vector only ranked", topK: 5, rank: freq},
		{name: "cheap path", topK: 5, rank: memory.DefaultRankConfig()},
		{name: "cheap path one", topK: 1, rank: memory.DefaultRankConfig()},
		{name: "cheap path time window", topK: 5, rank: memory.DefaultRankConfig(), when: october},
	}
}

// TestSearch_WithheldRowsLeaveNoTraceInScoresOrPages — the limited caller's
// whole search result equals an unrestricted search over the corpus without the
// withheld rows, on every retrieval path, and so does what a rerank is shown.
func TestSearch_WithheldRowsLeaveNoTraceInScoresOrPages(t *testing.T) {
	for _, c := range whCases() {
		for setName, idx := range denySets {
			t.Run(c.name+"/"+setName, func(t *testing.T) {
				run := func(b *inprocess.Backend, w memory.WithholdFunc) (memory.SearchResult, []string) {
					rr := &reverseRanker{}
					if c.rerank {
						b.SetRanker(rr)
					}
					q := memory.SearchQuery{QueryText: "q", TopK: c.topK, When: c.when, Withhold: w,
						Rerank: memory.RerankOptions{Enabled: c.rerank, Candidates: 8}}
					res, err := b.Search(context.Background(), whScope, whScopeID, q, c.rank, c.dedup)
					if err != nil {
						t.Fatal(err)
					}
					return res, rr.seen
				}
				deny := denyMap("doc.chunk:", idx)
				b, rs := whFixture(t, "doc.chunk:", c.fts)
				got, gotSeen := run(b, withholdKeys(deny))
				rs.remove(t, deny)
				want, wantSeen := run(b, nil)
				assertSameResult(t, got, want)
				if !reflect.DeepEqual(gotSeen, wantSeen) {
					t.Errorf("the rerank was shown %q, want %q", gotSeen, wantSeen)
				}
			})
		}
	}
}

// TestRecall_WithheldRowsLeaveNoTraceInScoresOrPages — the same for a recall,
// over a store with and without a keyword leg (the second is recall's cheap path).
func TestRecall_WithheldRowsLeaveNoTraceInScoresOrPages(t *testing.T) {
	for _, fts := range []bool{true, false} {
		for setName, idx := range denySets {
			t.Run(fmt.Sprintf("fts=%v/%s", fts, setName), func(t *testing.T) {
				deny := denyMap("", idx)
				b, rs := whFixture(t, "", fts)
				recall := func(w memory.WithholdFunc) memory.RecallResult {
					res, err := b.Recall(context.Background(), whScope, whScopeID, memory.RecallQuery{Query: "q", TopK: 5, Withhold: w})
					if err != nil {
						t.Fatal(err)
					}
					return res
				}
				got := recall(withholdKeys(deny))
				rs.remove(t, deny)
				if want := recall(nil); !reflect.DeepEqual(got, want) {
					t.Errorf("recall differs from the corpus without the withheld rows:\n got %s\nwant %s", recallDump(got), recallDump(want))
				}
			})
		}
	}
}

// TestSearch_WithholdFillsThePageAndReportsTruncation — rows withheld at the top
// of a cheap-path window do not shorten the page: it is filled from the visible
// rows below, and `truncated` says more visible rows exist.
func TestSearch_WithholdFillsThePageAndReportsTruncation(t *testing.T) {
	b, _ := whFixture(t, "doc.chunk:", false)
	deny := denyMap("doc.chunk:", []int{0, 1, 2})
	res, err := b.Search(context.Background(), whScope, whScopeID,
		memory.SearchQuery{QueryText: "q", TopK: 5, Withhold: withholdKeys(deny)}, memory.DefaultRankConfig(), memory.DedupConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if got := entryKeys(res); got != "r03,r04,r05,r06,r07" || !res.Truncated {
		t.Errorf("page = %s truncated=%v, want r03..r07 and truncated", got, res.Truncated)
	}
}

// TestSearch_NoWithholdCostsWhatItDid — a search without a predicate, and one
// whose predicate withholds nothing, asks the store for exactly the windows it
// always did: one call per leg, at top_k+1 on the cheap path and 4*top_k hybrid.
func TestSearch_NoWithholdCostsWhatItDid(t *testing.T) {
	none := withholdKeys(nil)
	for _, c := range []struct {
		fts  bool
		w    memory.WithholdFunc
		want string
	}{
		{false, nil, "vec:6"},
		{false, none, "vec:6"},
		{true, nil, "vec:20,ft:20"},
		{true, none, "vec:20,ft:20"},
	} {
		b, rs := whFixture(t, "doc.chunk:", c.fts)
		if _, err := b.Search(context.Background(), whScope, whScopeID,
			memory.SearchQuery{QueryText: "q", TopK: 5, Withhold: c.w}, memory.DefaultRankConfig(), memory.DedupConfig{}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(rs.calls, ","); got != c.want {
			t.Errorf("fts=%v withhold=%v: store calls %s, want %s", c.fts, c.w != nil, got, c.want)
		}
	}
}

// TestSearch_WithholdRequeriesAtMostOnce — however much is withheld, a search
// asks each leg at most twice: its own window, then the store's whole window.
func TestSearch_WithholdRequeriesAtMostOnce(t *testing.T) {
	all := func(_ context.Context, _ store.MemoryScope, _ string, keys []string) (map[string]bool, error) {
		out := map[string]bool{}
		for _, k := range keys {
			out[k] = true
		}
		return out, nil
	}
	b, rs := whFixture(t, "doc.chunk:", true)
	res, err := b.Search(context.Background(), whScope, whScopeID,
		memory.SearchQuery{QueryText: "q", TopK: 5, Withhold: all}, memory.DefaultRankConfig(), memory.DedupConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 0 || res.Truncated {
		t.Errorf("everything withheld, got %s truncated=%v", entryKeys(res), res.Truncated)
	}
	if got := strings.Join(rs.calls, ","); got != "vec:20,ft:20,vec:51,ft:51" {
		t.Errorf("store calls %s, want one window then the store's whole window", got)
	}
}

func assertSameResult(t *testing.T, got, want memory.SearchResult) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("result differs from the corpus without the withheld rows:\n got %s\nwant %s", resultDump(got), resultDump(want))
	}
}

func entryKeys(res memory.SearchResult) string {
	var ks []string
	for _, e := range res.Entries {
		ks = append(ks, strings.TrimPrefix(e.Key, "doc.chunk:"))
	}
	return strings.Join(ks, ",")
}

func resultDump(r memory.SearchResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "keys=[%s] truncated=%v dedup_dropped=%d", entryKeys(r), r.Truncated, r.DedupDropped)
	fmt.Fprintf(&b, " rank_scores=%v", r.RankScores)
	var sem []float64
	var vals []string
	for _, e := range r.Entries {
		sem = append(sem, e.SemanticScore)
		vals = append(vals, string(e.Value))
	}
	fmt.Fprintf(&b, " semantic=%v", sem)
	if r.Rerank != nil {
		fmt.Fprintf(&b, " rerank=%+v", *r.Rerank)
	}
	if r.TimeFilter != nil {
		fmt.Fprintf(&b, " time=%+v", *r.TimeFilter)
	}
	sort.Strings(vals)
	fmt.Fprintf(&b, " values=%d", len(vals))
	return b.String()
}

// TestSearch_WithholdKeepsRowsOutOfMergedFrom — the backend's own layer, with
// no check after it: a withheld near-duplicate is never folded into a kept hit's
// merged_from, though without the predicate it is.
func TestSearch_WithholdKeepsRowsOutOfMergedFrom(t *testing.T) {
	merge := memory.DedupConfig{Enabled: true, Threshold: 0.95, Mode: "merge"}
	deny := denyMap("doc.chunk:", []int{1})
	b, _ := whFixture(t, "doc.chunk:", true)
	search := func(w memory.WithholdFunc) string {
		res, err := b.Search(context.Background(), whScope, whScopeID,
			memory.SearchQuery{QueryText: "q", TopK: 5, Withhold: w}, memory.DefaultRankConfig(), merge)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := json.Marshal(res.Entries)
		return string(out)
	}
	if got := search(nil); !strings.Contains(got, "row 01") {
		t.Fatalf("without the predicate r01 is not merged into a hit, so the check below is vacuous: %s", got)
	}
	if got := search(withholdKeys(deny)); strings.Contains(got, "row 01") || strings.Contains(got, "doc.chunk:r01") {
		t.Errorf("a withheld row rode into a kept hit: %s", got)
	}
}

func recallDump(r memory.RecallResult) string {
	var b strings.Builder
	for _, f := range r.Facts {
		fmt.Fprintf(&b, "%s:%v ", f.ID, f.Score)
	}
	return b.String()
}
