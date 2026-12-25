package store

import (
	"context"
	"strconv"
	"testing"
)

// walkRows is a WalkPager over n rows, ids 0..n-1; a cursor is the next id.
type walkRows int

func (n walkRows) ListWalks(_ context.Context, _ WalkFilter, limit int, cursor string) ([]Run, string, error) {
	from, _ := strconv.Atoi(cursor)
	var out []Run
	for i := from; i < int(n) && len(out) < limit; i++ {
		out = append(out, Run{ID: strconv.Itoa(i)})
	}
	if from+len(out) >= int(n) {
		return out, "", nil
	}
	return out, strconv.Itoa(from + len(out)), nil
}

func TestCollectWalks_PagesEveryKeptRowOnceAndStopsAtTheCap(t *testing.T) {
	odd := func(r Run) bool { i, _ := strconv.Atoi(r.ID); return i%2 == 1 }
	var got []Run
	cursor := ""
	for range 20 {
		page, next, err := CollectWalks(context.Background(), walkRows(25), WalkFilter{}, odd, 5, cursor)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > 5 {
			t.Fatalf("a page of %d, limit 5", len(page))
		}
		got = append(got, page...)
		if cursor = next; next == "" {
			break
		}
	}
	if len(got) != 12 {
		t.Fatalf("kept %d rows, want 12", len(got))
	}
	for i, r := range got {
		if r.ID != strconv.Itoa(2*i+1) {
			t.Errorf("row %d is %s, want %d", i, r.ID, 2*i+1)
		}
	}
	// Nothing kept in a large table: the read stops, and says it can go on.
	none, next, err := CollectWalks(context.Background(), walkRows(5000), WalkFilter{}, func(Run) bool { return false }, 100, "")
	if err != nil || len(none) != 0 || next != strconv.Itoa(CollectRunsScanCap) {
		t.Errorf("scan = %d rows, next %q, %v; want to stop at %d", len(none), next, err, CollectRunsScanCap)
	}
}
