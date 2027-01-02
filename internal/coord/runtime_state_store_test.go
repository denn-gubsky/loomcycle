package coord_test

import (
	"cmp"
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/pause"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// runtimeStateRow opens the real pause-state row, set to running for the test
// and again after it.
func runtimeStateRow(t *testing.T) *coord.RuntimeStateStore {
	t.Helper()
	dsn := os.Getenv("LOOMCYCLE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("LOOMCYCLE_TEST_PG_DSN not set; skipping coord integration tests.")
	}
	pool, err := pgxpool.New(context.Background(), cmp.Or(os.Getenv("LOOMCYCLE_TEST_PG_POOLER_DSN"), dsn))
	if err != nil {
		t.Fatalf("dial pg: %v", err)
	}
	reset := func() {
		if _, err := pool.Exec(context.Background(),
			`UPDATE runtime_state SET state = 'running', state_changed_at = clock_timestamp(), paused_at = NULL`); err != nil {
			t.Errorf("reset runtime_state: %v", err)
		}
	}
	reset()
	t.Cleanup(func() { reset(); pool.Close() })
	return coord.NewRuntimeStateStore(pool)
}

func TestRuntimeStateStore_SwapNeedsTheVersionItSaw(t *testing.T) {
	row, ctx := runtimeStateRow(t), context.Background()
	_, seen, err := row.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	at, swapped, err := row.Swap(ctx, seen, "pausing", 0)
	if err != nil || !swapped || !at.After(seen) {
		t.Fatalf("Swap = %v, %v, %v; want a later version than %v", at, swapped, err, seen)
	}
	if _, swapped, err := row.Swap(ctx, seen, "running", 0); err != nil || swapped {
		t.Fatalf("Swap from an old version = %v, %v; want refused", swapped, err)
	}
	if state, now, err := row.Get(ctx); err != nil || state != "pausing" || !now.Equal(at) {
		t.Fatalf("Get = %s, %v, %v; want pausing at %v", state, now, err, at)
	}

	// Of many replicas writing from one version, one wins.
	var wg sync.WaitGroup
	wins := make(chan time.Time, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			at, swapped, err := row.Swap(ctx, at, "paused", 3)
			if err != nil {
				t.Errorf("Swap: %v", err)
			}
			if swapped {
				wins <- at
			}
		}()
	}
	wg.Wait()
	if len(wins) != 1 {
		t.Errorf("%d of 8 concurrent swaps won, want 1", len(wins))
	}
}

// Two managers on the real row, and no backplane message ever arriving: a
// replica that reads the row stops its runs, and wakes them again.
func TestRuntimeStateStore_AReplicaThatReadsTheRowMovesItsRuns(t *testing.T) {
	row := runtimeStateRow(t)
	replica := func() *pause.Manager {
		s, err := teststore.Open(t, ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		m := pause.NewManager(s, 50*time.Millisecond)
		m.SetRuntimeStateStore(row, time.Nanosecond)
		return m
	}
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	a, b := replica(), replica()

	stop := b.PauseCh()
	if _, err := a.Pause(context.Background(), 0); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if b.State() == pause.StateRunning || !closed(stop) {
		t.Fatalf("the other replica reads %s and its runs were told to stop: %v", b.State(), closed(stop))
	}
	wake, _ := b.BeginPark("r")
	if _, err := a.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if b.State() != pause.StateRunning || !closed(wake) {
		t.Fatalf("the other replica reads %s and its parked run was woken: %v", b.State(), closed(wake))
	}
}
