package retention

import (
	"context"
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
	// user (3 removed, limit 5), then tenant with the 2 left; run has no documents
	// and agent is never reached once the bound is spent.
	if len(p.scopes) != 2 || p.scopes[0] != "user/u1" || p.scopes[1] != "tenant/t" || p.limits[1] != 2 {
		t.Errorf("scopes %v limits %v, want user then tenant with the remaining 2", p.scopes, p.limits)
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
