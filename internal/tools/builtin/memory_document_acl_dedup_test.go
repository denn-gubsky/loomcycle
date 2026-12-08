package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A search hands the model more than its hits' own rows: a merge dedup folds a
// dropped near-duplicate's key and text into the surviving hit, and a rerank is
// shown the candidate texts. Neither may carry a document the caller's
// access-control set denies it reading. Fixture: leakCorpus.

const mergeSearch = `{"op":"search","scope":"tenant","query":"savepoint nesting gamma","top_k":10,` +
	`"dedup":{"enabled":true,"threshold":0.8,"mode":"merge"}}`

// TestMemorySearch_MergeDedupCarriesNoACLDeniedText — a read-denied document's
// chunk does not ride into a readable hit's merged_from: its text and key appear
// nowhere in the result, and the readable hit is kept.
func TestMemorySearch_MergeDedupCarriesNoACLDeniedText(t *testing.T) {
	m, open, limited, c := leakCorpus(t)

	res := memRun(t, m, open, mergeSearch)
	if res.IsError {
		t.Fatalf("search: %s", res.Text)
	}
	// The fixture is what the limited-caller assertion needs: for a caller
	// nothing denies, the restricted chunk is folded into the readable hit.
	if !strings.Contains(res.Text, "merged_from") || !strings.Contains(res.Text, restrictedMarker) {
		t.Fatalf("the restricted chunk was not merged into the readable hit for an unrestricted caller: %s", res.Text)
	}

	res = memRun(t, m, limited, mergeSearch)
	if res.IsError {
		t.Fatalf("search: %s", res.Text)
	}
	if strings.Contains(res.Text, restrictedMarker) || strings.Contains(res.Text, c.restricted) {
		t.Errorf("a read-denied document's text or key came back: %s", res.Text)
	}
	if got := memHitKeys(t, m, limited, mergeSearch); !got[chunkBodyKey(c.readable)] {
		t.Errorf("the readable hit is missing: %v", got)
	}
}

// spyRanker records every candidate text a rerank is shown, and keeps the order.
type spyRanker struct{ seen []string }

func (s *spyRanker) Rank(_ context.Context, _ string, texts []string, _ int) ([]int, memrank.RerankReport) {
	s.seen = append(s.seen, texts...)
	return nil, memrank.RerankReport{Reason: "spy"}
}

// TestMemorySearch_RerankIsNeverShownACLDeniedText — the reranker may be an
// external model; a candidate the caller may not read is never sent to it.
func TestMemorySearch_RerankIsNeverShownACLDeniedText(t *testing.T) {
	m, open, limited, _ := leakCorpus(t)
	spy := &spyRanker{}
	m.Reranker = spy
	withRerank := func(ctx context.Context) context.Context {
		return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Memory.Rerank = rerankOn() })
	}
	body := `{"op":"search","scope":"tenant","query":"savepoint nesting gamma","top_k":10,"sources":["documents"]}`

	if res := memRun(t, m, withRerank(limited), body); res.IsError {
		t.Fatalf("search: %s", res.Text)
	}
	if len(spy.seen) == 0 {
		t.Fatal("the rerank was not asked; the test cannot tell what it was shown")
	}
	for _, s := range spy.seen {
		if strings.Contains(s, restrictedMarker) {
			t.Errorf("the reranker was shown a read-denied document's text: %q", s)
		}
	}

	spy.seen = nil
	if res := memRun(t, m, withRerank(open), body); res.IsError {
		t.Fatalf("search: %s", res.Text)
	}
	if !strings.Contains(strings.Join(spy.seen, "\n"), restrictedMarker) {
		t.Errorf("for a caller nothing denies, the rerank lost a candidate: %q", spy.seen)
	}
}

// TestDropUnreadableSearchHits_StripsACLDeniedMergedFrom — a backend that merges
// where the pre-dedup check cannot reach (a remote service) hands back a kept hit
// carrying a denied chunk in merged_from; the check after the search removes that
// entry and keeps the hit. With every entry removed the hit's own value is
// restored, so nothing says a merge happened.
func TestDropUnreadableSearchHits_StripsACLDeniedMergedFrom(t *testing.T) {
	m, open, limited, c := leakCorpus(t)
	merged := func() *memrank.SearchResult {
		v := json.RawMessage(`{"value":{"body":"savepoint nesting gamma readable"},"merged_from":[{"key":"` +
			chunkBodyKey(c.restricted) + `","value":{"body":"savepoint nesting ` + restrictedMarker + `"}}]}`)
		return &memrank.SearchResult{
			Entries:    []store.MemorySearchEntry{{MemoryEntry: store.MemoryEntry{Key: chunkBodyKey(c.readable), Value: v}}},
			RankScores: []float64{1},
		}
	}

	res := merged()
	if err := m.dropUnreadableSearchHits(limited, store.MemoryScopeTenant, "", res, nil); err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 1 {
		t.Fatalf("the readable hit was dropped: %+v", res.Entries)
	}
	if got := string(res.Entries[0].Value); got != `{"body":"savepoint nesting gamma readable"}` {
		t.Errorf("value = %s, want the readable hit's own value alone", got)
	}

	res = merged()
	if err := m.dropUnreadableSearchHits(open, store.MemoryScopeTenant, "", res, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res.Entries[0].Value), restrictedMarker) {
		t.Errorf("a caller nothing denies lost the merged entry: %s", res.Entries[0].Value)
	}

	// A caller that may not read the scope's documents at all: a note kept,
	// the document folded into it removed.
	res = merged()
	res.Entries[0].Key = "notes/n1"
	DropDocumentHits(res, nil)
	if len(res.Entries) != 1 || strings.Contains(string(res.Entries[0].Value), restrictedMarker) {
		t.Errorf("DropDocumentHits left a document in merged_from: %+v", res.Entries)
	}
}
