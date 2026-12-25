package store

import "context"

// WalkPager is the slice of Store CollectWalks reads.
type WalkPager interface {
	ListWalks(ctx context.Context, f WalkFilter, limit int, cursor string) ([]Run, string, error)
}

// CollectWalks is one page of a listing of walks for a caller who may not see
// every row the filter matches: up to limit runs that keep accepts, newest
// first, reading on past the ones it drops. It reads at most
// CollectRunsScanCap rows, so a page can be short, or empty, with a cursor
// that goes on: only an empty cursor is the end.
func CollectWalks(ctx context.Context, st WalkPager, f WalkFilter, keep func(Run) bool, limit int, cursor string) (runs []Run, next string, err error) {
	for scanned := 0; ; {
		// Never more than is still wanted: the cursor stands after the last row
		// read, so a kept row beyond the limit would be lost.
		page, after, err := st.ListWalks(ctx, f, limit-len(runs), cursor)
		if err != nil {
			return nil, "", err
		}
		for _, r := range page {
			if keep(r) {
				runs = append(runs, r)
			}
		}
		scanned += len(page)
		if after == "" || len(runs) >= limit || scanned >= CollectRunsScanCap {
			return runs, after, nil
		}
		cursor = after
	}
}
