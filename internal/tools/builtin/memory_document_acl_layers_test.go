package builtin

import (
	"context"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/backends/inprocess"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A read-denied document is kept out of a search in two layers: the backend
// withholds its rows before it ranks (SearchQuery.Withhold), and the tool drops
// them again from what comes back. Each layer is pinned here on its own.
// Fixture: leakCorpus.

// blindBackend is the in-process backend made to ignore Withhold, as a remote
// backend does: everything it returns is checked by the tool's after-filter
// alone.
type blindBackend struct{ *inprocess.Backend }

func (b blindBackend) Search(ctx context.Context, scope store.MemoryScope, scopeID string, q memrank.SearchQuery,
	rank memrank.RankConfig, dedup memrank.DedupConfig) (memrank.SearchResult, error) {
	q.Withhold = nil
	return b.Backend.Search(ctx, scope, scopeID, q, rank, dedup)
}

func (b blindBackend) Recall(ctx context.Context, scope store.MemoryScope, scopeID string, q memrank.RecallQuery) (memrank.RecallResult, error) {
	q.Withhold = nil
	return b.Backend.Recall(ctx, scope, scopeID, q)
}

// TestMemorySearch_MergeBackstopStripsACLDeniedTextFromABackendThatIgnoresWithhold
// — a backend that merges where Withhold cannot reach folds the denied chunk
// into the readable hit; the tool's check after the search removes it.
func TestMemorySearch_MergeBackstopStripsACLDeniedTextFromABackendThatIgnoresWithhold(t *testing.T) {
	m, _, limited, c := leakCorpus(t)
	m.Backend = blindBackend{inprocess.New(m.Store, m.Embedder)}

	// What the after-filter is handed: the denied chunk folded into the
	// readable hit, so the assertion below is not vacuous.
	raw, err := m.Backend.Search(limited, store.MemoryScopeTenant, "",
		memrank.SearchQuery{QueryText: "savepoint nesting gamma", TopK: 10, Withhold: m.withholdUnreadable},
		memrank.DefaultRankConfig(), memrank.DedupConfig{Enabled: true, Threshold: 0.8, Mode: "merge"})
	if err != nil {
		t.Fatal(err)
	}
	folded := false
	for _, e := range raw.Entries {
		folded = folded || strings.Contains(string(e.Value), restrictedMarker)
	}
	if !folded {
		t.Fatalf("the blind backend did not fold the denied chunk into a hit: %+v", raw.Entries)
	}

	res := memRun(t, m, limited, mergeSearch)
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

// TestRecallFallback_BackstopDropsACLDeniedFactFromABackendThatIgnoresWithhold —
// the Recall fallback's after-filter alone keeps a fact homed in a denied
// document out.
func TestRecallFallback_BackstopDropsACLDeniedFactFromABackendThatIgnoresWithhold(t *testing.T) {
	m, _, limited, c := leakCorpus(t)
	homeFactIn(t, m, c.restricted, "savepoint nesting gamma "+restrictedMarker+" fact")
	homeFactIn(t, m, c.readable, "savepoint nesting gamma readable fact")
	m.Backend = blindBackend{inprocess.New(m.Store, m.Embedder)}

	got := recallText(t, &Recall{Memory: m}, limited)
	if strings.Contains(got, restrictedMarker) {
		t.Errorf("a fact homed in a read-denied document came back through Recall: %s", got)
	}
	if !strings.Contains(got, "readable fact") {
		t.Errorf("the readable fact is missing: %s", got)
	}
}

// TestMemorySearch_ACLDeniedRowsLeaveTheAnswerAsIfAbsent — the limited caller's
// whole answer, rank_score included, is what an unrestricted caller gets once
// the denied document is deleted. A fused score below 2/60 on the top readable
// hit would say a hidden row outranked it on a leg.
func TestMemorySearch_ACLDeniedRowsLeaveTheAnswerAsIfAbsent(t *testing.T) {
	for _, body := range []string{
		`{"op":"search","scope":"tenant","query":"savepoint nesting","top_k":10}`,
		`{"op":"search","scope":"tenant","query":"savepoint nesting","top_k":1}`,
		mergeSearch,
		`{"op":"recall","scope":"tenant","query":"savepoint nesting","top_k":10}`,
	} {
		t.Run(body, func(t *testing.T) {
			m, open, limited, c := leakCorpus(t)
			homeFactIn(t, m, c.restricted, "savepoint nesting "+restrictedMarker+" fact")
			homeFactIn(t, m, c.readable, "savepoint nesting gamma readable fact")
			got := memRun(t, m, limited, body)
			if got.IsError {
				t.Fatalf("search: %s", got.Text)
			}
			if _, r := docExec(t, c.docs, open, `{"op":"delete_document","scope":"tenant","id":"`+c.restrictedDoc+`"}`); r.IsError {
				t.Fatalf("delete_document: %s", r.Text)
			}
			want := memRun(t, m, open, body)
			if want.IsError {
				t.Fatalf("search: %s", want.Text)
			}
			if got.Text != want.Text {
				t.Errorf("the limited caller's answer differs from one over the corpus without the denied document:\n got %s\nwant %s",
					got.Text, want.Text)
			}
		})
	}
}
