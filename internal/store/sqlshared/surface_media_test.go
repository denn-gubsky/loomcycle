package sqlshared

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeTxDB struct {
	DB
	txs int
}

func (d *fakeTxDB) InTx(_ context.Context, fn func(Querier) error) error {
	d.txs++
	return fn(nil)
}

func TestDeleteEachSurfaceMedia_PausesAfterLargeDeletesOnly(t *testing.T) {
	round := func(size int64) time.Duration {
		start := time.Now()
		n, freed, err := deleteEachSurfaceMedia(context.Background(), &fakeTxDB{}, 4, func(Querier, int) (int64, bool, error) {
			return size, true, nil
		})
		if err != nil || n != 4 || freed != 4*size {
			t.Fatalf("%d removed, %d bytes, %v", n, freed, err)
		}
		return time.Since(start)
	}
	// Two of half the bound make a pause; none follows the last.
	if d := round(surfaceMediaPauseBytes / 2); d < surfaceMediaPause {
		t.Errorf("no pause between large deletes: %s", d)
	}
	if d := round(surfaceMediaPauseBytes); d < 3*surfaceMediaPause {
		t.Errorf("%s for 4 deletes of the bound, want 3 pauses", d)
	}
	// Nothing sleeps for small ones: a cancelled context, which only a pause
	// looks at, goes unseen.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for size, want := range map[int64]int{100: 4, surfaceMediaPauseBytes: 1} {
		n, _, err := deleteEachSurfaceMedia(ctx, &fakeTxDB{}, 4, func(Querier, int) (int64, bool, error) { return size, true, nil })
		if n != want || (err != nil) != (want == 1) {
			t.Errorf("deletes of %d bytes, cancelled: %d removed, %v; want %d", size, n, err, want)
		}
	}
}

func TestDeleteEachSurfaceMedia_StopsWhenTheDatabaseFails(t *testing.T) {
	bad := errors.New("busy")
	for name, c := range map[string]struct {
		fails    func(i int) bool
		txs, got int
	}{
		"every one":       {func(int) bool { return true }, surfaceMediaMaxFailures, 0},
		"every other one": {func(i int) bool { return i%2 == 0 }, 10, 5},
	} {
		db := &fakeTxDB{}
		n, _, err := deleteEachSurfaceMedia(context.Background(), db, 10, func(_ Querier, i int) (int64, bool, error) {
			if c.fails(i) {
				return 0, false, bad
			}
			return 1, true, nil
		})
		if !errors.Is(err, bad) || n != c.got || db.txs != c.txs {
			t.Errorf("%s fails: %d removed in %d transactions, %v; want %d in %d", name, n, db.txs, err, c.got, c.txs)
		}
	}
}
