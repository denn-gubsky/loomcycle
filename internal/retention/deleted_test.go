package retention

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

type fakeDeletedPurger struct {
	cutoffs []int64
	limits  []int
	scopes  []string
	perCall int
}

func (f *fakeDeletedPurger) PurgeDeleted(_ context.Context, key sqlmem.ScopeKey, _ store.MemoryScope, cutoff int64, limit int) (int, error) {
	f.cutoffs = append(f.cutoffs, cutoff)
	f.limits = append(f.limits, limit)
	f.scopes = append(f.scopes, key.Scope+"/"+key.ScopeID)
	return min(f.perCall, limit), nil
}

type fakeScopes []sqlmem.ScopeKey

func (f fakeScopes) ListScopes(context.Context) ([]sqlmem.ScopeKey, error) { return f, nil }

// The cutoff is now minus the window, every document-bearing scope is asked, and
// one pass removes at most PerPass across them all.
func TestDeletedSweeper_CutsAtTheWindowAndBoundsEachPass(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	p := &fakeDeletedPurger{perCall: 3}
	s := NewDeletedSweeper(DeletedConfig{
		Window: 30 * 24 * time.Hour, PerPass: 5, Purger: p, Now: func() time.Time { return now },
		Scopes: fakeScopes{{Tenant: "t", Scope: "user", ScopeID: "u1"}, {Tenant: "t", Scope: "run", ScopeID: "r"}, {Tenant: "t", Scope: "tenant", ScopeID: "t"}, {Tenant: "t", Scope: "agent", ScopeID: "a"}},
	})
	n, err := s.SweepOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Errorf("removed %d, want the pass bound 5", n)
	}
	if want := now.Add(-30 * 24 * time.Hour).UnixNano(); len(p.cutoffs) == 0 || p.cutoffs[0] != want {
		t.Errorf("cutoffs %v, want %d", p.cutoffs, want)
	}
	// The first scope gets the whole bound and the second what it left; the
	// third is not reached, and the run scope, which has no documents, never is.
	if len(p.scopes) != 2 || p.limits[0] != 5 || p.limits[1] != 2 || p.scopes[0] == p.scopes[1] || slices.Contains(p.scopes, "run/r") {
		t.Errorf("scopes %v limits %v, want two scopes with documents, limited to 5 and 2", p.scopes, p.limits)
	}
}

type fakeLock struct{ acquire bool }

func (f fakeLock) TryRun(ctx context.Context, _ int64, fn func(context.Context) error) (bool, error) {
	if !f.acquire {
		return false, nil
	}
	return true, fn(ctx)
}

// A sweeper with no window or no purger does not run at all.
func TestDeletedSweeper_RunWithoutAWindowDoesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := &fakeDeletedPurger{}
	NewDeletedSweeper(DeletedConfig{Purger: p, Scopes: fakeScopes{{Scope: "user", ScopeID: "u"}}, AdvisoryLock: fakeLock{true}}).Run(ctx)
	if len(p.cutoffs) != 0 {
		t.Errorf("a sweeper with no window purged")
	}
}

type fakePreviousPurger struct {
	cutoffs []time.Time
	limits  []int
	n       int
}

func (f *fakePreviousPurger) MemoryPreviousSweep(_ context.Context, cutoff time.Time, limit int) (int, error) {
	f.cutoffs = append(f.cutoffs, cutoff)
	f.limits = append(f.limits, limit)
	return min(f.n, limit), nil
}

// RFC HW §3.5: previous Memory values go at the same window as deleted
// documents, inside the same pass bound, and with no Document tool wired (a
// deployment without SQL Memory still keeps previous values).
func TestDeletedSweeper_RemovesPreviousMemoryValuesAtTheSameWindow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	prev := &fakePreviousPurger{n: 2}
	s := NewDeletedSweeper(DeletedConfig{Window: 7 * 24 * time.Hour, PerPass: 5, Previous: prev, Now: func() time.Time { return now }})
	n, err := s.SweepOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || len(prev.cutoffs) != 1 || !prev.cutoffs[0].Equal(now.Add(-7*24*time.Hour)) || prev.limits[0] != 5 {
		t.Fatalf("removed %d, cutoffs %v limits %v; want 2 at now-7d within the bound 5", n, prev.cutoffs, prev.limits)
	}

	// With documents too, previous values take what the documents left of the bound.
	docs := &fakeDeletedPurger{perCall: 4}
	prev = &fakePreviousPurger{n: 9}
	s = NewDeletedSweeper(DeletedConfig{Window: time.Hour, PerPass: 5, Purger: docs, Previous: prev, Now: func() time.Time { return now },
		Scopes: fakeScopes{{Tenant: "t", Scope: "user", ScopeID: "u1"}}})
	if n, _ := s.SweepOnce(context.Background()); n != 5 || len(prev.limits) != 1 || prev.limits[0] != 1 {
		t.Fatalf("removed %d, previous limits %v; want 5 in all, previous values limited to the 1 left", n, prev.limits)
	}
}

// backlogPurger is a sweep with more work than one pass: every scope always has
// a deleted document left, or (slow) takes until the pass's deadline.
type backlogPurger struct {
	purged map[string]int
	slow   bool
}

func (f *backlogPurger) PurgeDeleted(ctx context.Context, key sqlmem.ScopeKey, _ store.MemoryScope, _ int64, _ int) (int, error) {
	f.purged[key.ScopeID]++
	if f.slow {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	return 1, nil
}

func userScopes(n int) fakeScopes {
	var out fakeScopes
	for i := range n {
		out = append(out, sqlmem.ScopeKey{Tenant: "t", Scope: "user", ScopeID: "u" + strconv.Itoa(i)})
	}
	return out
}

// A pass that ends on its removal bound does not start over at the first scope:
// every scope is purged within a bounded number of passes, however much the
// earlier ones still have.
func TestDeletedSweeper_ReachesEveryScopeWhenTheRemovalBoundEndsEachPass(t *testing.T) {
	p := &backlogPurger{purged: map[string]int{}}
	s := NewDeletedSweeper(DeletedConfig{Window: time.Hour, PerPass: 2, Purger: p, Scopes: userScopes(7)})
	for range 4 { // ceil(7 scopes / 2 per pass)
		if _, err := s.SweepOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.purged) != 7 {
		t.Errorf("purged %v after 4 passes, want all 7 scopes", p.purged)
	}
}

// shortPass is a pass whose time budget runs out: the sweep's own budget is
// derived from the caller's context, so the earlier deadline is the one it gets.
func shortPass(t *testing.T, s *DeletedSweeper) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := s.SweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
}

// The same for the time budget, at its worst: every scope uses a whole pass.
func TestDeletedSweeper_ReachesEveryScopeWhenTheTimeBudgetEndsEachPass(t *testing.T) {
	p := &backlogPurger{purged: map[string]int{}, slow: true}
	var logs bytes.Buffer
	s := NewDeletedSweeper(DeletedConfig{Window: time.Hour, Purger: p, Scopes: userScopes(4),
		Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	for range 4 {
		shortPass(t, s)
	}
	if len(p.purged) != 4 {
		t.Errorf("purged %v after 4 passes, want all 4 scopes", p.purged)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "scopes_left=3") {
		t.Errorf("no warning with the count of scopes left:\n%s", logs.String())
	}
}

// Previous Memory values run after the scopes, so passes the scopes use up
// must not leave them out for ever.
func TestDeletedSweeper_PreviousValuesAreNotStarvedByTheScopes(t *testing.T) {
	for name, slow := range map[string]bool{"removal bound": false, "time budget": true} {
		t.Run(name, func(t *testing.T) {
			p := &backlogPurger{purged: map[string]int{}, slow: slow}
			prev := &fakePreviousPurger{n: 1}
			s := NewDeletedSweeper(DeletedConfig{Window: time.Hour, PerPass: 1, Purger: p, Scopes: userScopes(3), Previous: prev})
			for range 6 {
				shortPass(t, s)
			}
			if len(prev.limits) == 0 {
				t.Errorf("previous values were never swept")
			}
			if len(p.purged) != 3 {
				t.Errorf("purged %v, want all 3 scopes", p.purged)
			}
		})
	}
}

// A scope the deadline cuts off part way through a pass gets the next pass
// from its start, with the whole budget.
func TestDeletedSweeper_ResumesAtAScopeTheBudgetCutOff(t *testing.T) {
	var calls []string
	p := purgeFunc(func(ctx context.Context, key sqlmem.ScopeKey) {
		calls = append(calls, key.ScopeID)
		if len(calls) == 2 {
			<-ctx.Done()
		}
	})
	s := NewDeletedSweeper(DeletedConfig{Window: time.Hour, Purger: p, Scopes: userScopes(3)})
	shortPass(t, s)
	shortPass(t, s)
	if len(calls) < 3 || calls[0] == calls[1] || calls[2] != calls[1] {
		t.Errorf("calls %v, want the second scope again at the start of the second pass", calls)
	}
}

type purgeFunc func(context.Context, sqlmem.ScopeKey)

func (f purgeFunc) PurgeDeleted(ctx context.Context, key sqlmem.ScopeKey, _ store.MemoryScope, _ int64, _ int) (int, error) {
	f(ctx, key)
	return 0, nil
}

// memPosition is the stored position, shared by the sweepers of a test.
type memPosition struct {
	at   int64
	fail bool
}

func (m *memPosition) GetChangeSubscriptionCursor(_ context.Context, name string) (int64, error) {
	if m.fail || name != deletedPositionName {
		return 0, errors.New("no position")
	}
	return m.at, nil
}

func (m *memPosition) SetChangeSubscriptionCursor(ctx context.Context, name string, at int64) error {
	if m.fail || name != deletedPositionName {
		return errors.New("no position")
	}
	m.at = at
	return ctx.Err()
}

// Every pass here is made by a new sweeper: a process that restarts before the
// next pass, or another replica that won the lock.
func TestDeletedSweeper_GoesOnWhereAnEarlierProcessStopped(t *testing.T) {
	for name, slow := range map[string]bool{"removal bound": false, "time budget": true} {
		t.Run(name, func(t *testing.T) {
			p := &backlogPurger{purged: map[string]int{}, slow: slow}
			prev := &fakePreviousPurger{n: 1}
			pos := &memPosition{}
			for range 6 {
				shortPass(t, NewDeletedSweeper(DeletedConfig{Window: time.Hour, PerPass: 1, Purger: p, Scopes: userScopes(3), Previous: prev, Position: pos}))
			}
			if len(p.purged) != 3 || len(prev.limits) == 0 {
				t.Errorf("6 passes purged %v and previous values %d times, want all 3 scopes and at least once", p.purged, len(prev.limits))
			}
		})
	}
}

// A scope that panics is not the first one of the next process too.
func TestDeletedSweeper_StoresThePositionWhenAScopePanics(t *testing.T) {
	var calls []string
	p := purgeFunc(func(_ context.Context, key sqlmem.ScopeKey) {
		calls = append(calls, key.ScopeID)
		if len(calls) == 1 {
			panic("bad scope")
		}
	})
	pos := &memPosition{}
	cfg := DeletedConfig{Window: time.Hour, Purger: p, Scopes: userScopes(3), Position: pos}
	func() {
		defer func() { _ = recover() }()
		_, _ = NewDeletedSweeper(cfg).SweepOnce(context.Background())
	}()
	shortPass(t, NewDeletedSweeper(cfg))
	if len(calls) != 4 || calls[1] == calls[0] {
		t.Errorf("calls %v, want the next process to start past the scope that panicked", calls)
	}
}

// A store that fails leaves the position in memory: the round goes on.
func TestDeletedSweeper_KeepsItsPlaceWhenThePositionCannotBeStored(t *testing.T) {
	p := &backlogPurger{purged: map[string]int{}}
	s := NewDeletedSweeper(DeletedConfig{Window: time.Hour, PerPass: 1, Purger: p, Scopes: userScopes(3), Position: &memPosition{fail: true},
		Logger: slog.New(slog.DiscardHandler)})
	for range 3 {
		shortPass(t, s)
	}
	if len(p.purged) != 3 {
		t.Errorf("purged %v after 3 passes, want all 3 scopes", p.purged)
	}
}
