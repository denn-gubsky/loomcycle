package limits

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// midReadStore is a fakeStore whose TokenLimitsAll runs a hook between taking
// its answer and returning it, so a test can land a PutLimit in the window a
// reload reads the store in.
type midReadStore struct {
	fakeStore
	during func()
}

func (m *midReadStore) TokenLimitsAll(ctx context.Context) ([]store.TokenLimitRow, error) {
	rows, err := m.fakeStore.TokenLimitsAll(ctx)
	if m.during != nil {
		m.during()
	}
	return rows, err
}

// TestTracker_AReloadPicksUpALimitAnotherReplicaWrote: a limit row written
// after this replica seeded (by another replica's PUT /v1/_limits, or a gate
// provisioning a user there) is enforced here once the cache reloads.
func TestTracker_AReloadPicksUpALimitAnotherReplicaWrote(t *testing.T) {
	fs := &fakeStore{aggs: []store.UsageAggregate{agg("acme", "u1", 900, 0)}}
	tr := New(fs)
	if err := tr.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dec := tr.Check("acme", "u1"); !dec.Allowed {
		t.Fatalf("no row yet: want allowed, got %+v", dec)
	}

	fs.limits = []store.TokenLimitRow{{TenantID: "acme", Scope: "user", ScopeID: "u1", HardLimit: i64(500)}}
	if err := tr.ReloadLimits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dec := tr.Check("acme", "u1"); dec.Allowed {
		t.Fatalf("after reload the other replica's hard limit 500 (used 900) must refuse; got %+v", dec)
	}

	// A row another replica deleted stops applying too.
	fs.limits = nil
	if err := tr.ReloadLimits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dec := tr.Check("acme", "u1"); !dec.Allowed {
		t.Fatalf("after the row is gone the user is unlimited again; got %+v", dec)
	}
}

// TestTracker_AFailedReloadKeepsTheCachedLimits: a store fault during a reload
// must not leave a persisted budget unenforced.
func TestTracker_AFailedReloadKeepsTheCachedLimits(t *testing.T) {
	fs := &fakeStore{
		aggs:   []store.UsageAggregate{agg("acme", "u1", 900, 0)},
		limits: []store.TokenLimitRow{{TenantID: "acme", Scope: "tenant", HardLimit: i64(500)}},
	}
	tr := New(fs)
	if err := tr.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	fs.err = errors.New("store down")
	if err := tr.ReloadLimits(context.Background()); err == nil {
		t.Fatal("a failed read must be reported")
	}
	if dec := tr.Check("acme", "u1"); dec.Allowed {
		t.Fatalf("a failed reload dropped the cached hard limit; got %+v", dec)
	}
}

// TestTracker_AReloadNeverUndoesAWriteItRaced: a PutLimit or DeleteLimit that
// lands while a reload is reading the store is newer than what the reload
// read, so the reload must not overwrite it with the older snapshot.
func TestTracker_AReloadNeverUndoesAWriteItRaced(t *testing.T) {
	ms := &midReadStore{fakeStore: fakeStore{aggs: []store.UsageAggregate{agg("acme", "u1", 900, 0)}}}
	tr := New(ms)
	if err := tr.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	ms.during = func() {
		tr.PutLimit(store.TokenLimitRow{TenantID: "acme", Scope: "user", ScopeID: "u1", HardLimit: i64(500)})
	}
	if err := tr.ReloadLimits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dec := tr.Check("acme", "u1"); dec.Allowed {
		t.Fatalf("the reload's older snapshot undid a limit written during it; got %+v", dec)
	}
}

// TestRunLimitsReloader_ReloadsOnEveryTickUntilCancelled: the loop reloads on
// its interval and stops with its context.
func TestRunLimitsReloader_ReloadsOnEveryTickUntilCancelled(t *testing.T) {
	var reads atomic.Int64
	ms := &midReadStore{during: func() { reads.Add(1) }}
	tr := New(ms)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunLimitsReloader(ctx, tr, 5*time.Millisecond, false)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for reads.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("reloader read the store %d times in 5s, want at least 3", reads.Load())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reloader did not stop when its context was cancelled")
	}
}

// TestTracker_AUsageReloadCountsWhatAnotherReplicaSpent: tokens spent through
// another replica are in the shared ledger only; after a reload they count
// against this replica's budgets, in every scope.
func TestTracker_AUsageReloadCountsWhatAnotherReplicaSpent(t *testing.T) {
	for _, scope := range []store.TokenLimitRow{
		{TenantID: "acme", Scope: "user", ScopeID: "u1", HardLimit: i64(500)},
		{TenantID: "acme", Scope: "tenant", HardLimit: i64(500)},
		{Scope: "operator", HardLimit: i64(500)},
	} {
		t.Run(scope.Scope, func(t *testing.T) {
			fs := &fakeStore{limits: []store.TokenLimitRow{scope}}
			tr := New(fs)
			if err := tr.Seed(context.Background()); err != nil {
				t.Fatal(err)
			}
			tr.Add("acme", "u1", 100)
			fs.aggs = []store.UsageAggregate{agg("acme", "u1", 600, 0)}
			if dec := tr.Check("acme", "u1"); !dec.Allowed {
				t.Fatalf("before the reload: want allowed, got %+v", dec)
			}
			if err := tr.ReloadUsage(context.Background()); err != nil {
				t.Fatal(err)
			}
			if dec := tr.Check("acme", "u1"); dec.Allowed {
				t.Fatalf("600 of 500 spent across the replicas: want refused, got %+v", dec)
			}
		})
	}
}

// TestTracker_AUsageReloadNeverLowersACounter: the ledger read can miss a call
// this replica has counted (it landed during the read, or its row failed to
// write), and the counter keeps it.
func TestTracker_AUsageReloadNeverLowersACounter(t *testing.T) {
	fs := &fakeStore{limits: []store.TokenLimitRow{{TenantID: "acme", Scope: "user", ScopeID: "u1", HardLimit: i64(500)}}}
	tr := New(fs)
	if err := tr.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	tr.Add("acme", "u1", 600)
	fs.aggs = []store.UsageAggregate{agg("acme", "u1", 50, 0)}
	if err := tr.ReloadUsage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dec := tr.Check("acme", "u1"); dec.Allowed {
		t.Fatalf("the reload forgot this replica's own 600 tokens: %+v", dec)
	}
}

// TestTracker_AUsageReloadDropsLastMonthsRead: a ledger read the month boundary
// passed does not fill the new month's counters.
func TestTracker_AUsageReloadDropsLastMonthsRead(t *testing.T) {
	now := time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC)
	fs := &fakeStore{
		aggs:   []store.UsageAggregate{agg("acme", "u1", 900, 0)},
		limits: []store.TokenLimitRow{{TenantID: "acme", Scope: "user", ScopeID: "u1", HardLimit: i64(500)}},
	}
	tr := New(fs)
	tr.now = func() time.Time { return now }
	if err := tr.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The clock passes midnight once the reload has chosen January.
	calls := 0
	tr.now = func() time.Time {
		if calls++; calls > 1 {
			return now.Add(2 * time.Second)
		}
		return now
	}
	if err := tr.ReloadUsage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if dec := tr.Check("acme", "u1"); !dec.Allowed {
		t.Fatalf("January's usage counted in February: %+v", dec)
	}
}

// TestRunLimitsReloader_ReadsTheLedgerOnlyWhenItIsShared: one process already
// counts every call it makes, so it does not sum the ledger each interval.
func TestRunLimitsReloader_ReadsTheLedgerOnlyWhenItIsShared(t *testing.T) {
	for _, shared := range []bool{true, false} {
		fs := &countingLedger{fakeStore: fakeStore{limits: []store.TokenLimitRow{{Scope: "operator", HardLimit: i64(500)}}}}
		tr := New(fs)
		if err := tr.Seed(context.Background()); err != nil {
			t.Fatal(err)
		}
		seeded, reloads := fs.usage.Load(), fs.ceilings.Load()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); RunLimitsReloader(ctx, tr, time.Millisecond, shared) }()
		for fs.ceilings.Load() < reloads+3 {
			time.Sleep(time.Millisecond)
		}
		cancel()
		<-done
		if read := fs.usage.Load() > seeded; read != shared {
			t.Errorf("shared ledger %v: usage re-read = %v", shared, read)
		}
	}
}

// countingLedger counts the reads a reload makes.
type countingLedger struct {
	fakeStore
	usage, ceilings atomic.Int64
}

func (c *countingLedger) UsageReport(ctx context.Context, q store.UsageQuery) ([]store.UsageAggregate, error) {
	c.usage.Add(1)
	return c.fakeStore.UsageReport(ctx, q)
}

func (c *countingLedger) TokenLimitsAll(ctx context.Context) ([]store.TokenLimitRow, error) {
	c.ceilings.Add(1)
	return c.fakeStore.TokenLimitsAll(ctx)
}

// tenantLedger answers a usage read for the tenant asked, as the stores do,
// and notes whom it was asked for and whether the read was bounded.
type tenantLedger struct {
	fakeStore
	asked     []string
	unbounded bool
}

func (l *tenantLedger) UsageReport(ctx context.Context, q store.UsageQuery) ([]store.UsageAggregate, error) {
	l.asked = append(l.asked, q.TenantID)
	if _, ok := ctx.Deadline(); !ok {
		l.unbounded = true
	}
	var out []store.UsageAggregate
	for _, a := range l.aggs {
		if q.TenantID == "" || a.TenantID == q.TenantID {
			out = append(out, a)
		}
	}
	return out, l.err
}

// TestTracker_AUsageReloadReadsOnlyTheTenantsWithABudget: the ledger is found
// by tenant, so a reload does not add up everybody's month to enforce one
// tenant's budget. An operator budget, the shared tenant's and a long list
// need the whole.
func TestTracker_AUsageReloadReadsOnlyTheTenantsWithABudget(t *testing.T) {
	many := []store.TokenLimitRow{}
	for i := range maxTenantReads + 1 {
		many = append(many, store.TokenLimitRow{TenantID: fmt.Sprintf("t%d", i), Scope: "tenant", HardLimit: i64(500)})
	}
	user := store.TokenLimitRow{TenantID: "acme", Scope: "user", ScopeID: "u|1", HardLimit: i64(500)}
	tenant := store.TokenLimitRow{TenantID: "beta", Scope: "tenant", HardLimit: i64(500)}
	for name, tc := range map[string]struct {
		limits []store.TokenLimitRow
		want   []string
	}{
		"two tenants": {[]store.TokenLimitRow{user, tenant}, []string{"acme", "beta"}},
		"operator":    {[]store.TokenLimitRow{user, {Scope: "operator", HardLimit: i64(500)}}, []string{""}},
		"shared":      {[]store.TokenLimitRow{user, {Scope: "user", ScopeID: "u1", HardLimit: i64(500)}}, []string{""}},
		"many":        {many, []string{""}},
		"none":        {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			l := &tenantLedger{fakeStore: fakeStore{limits: tc.limits}}
			tr := New(l)
			if err := tr.Seed(context.Background()); err != nil {
				t.Fatal(err)
			}
			l.asked = nil
			l.aggs = []store.UsageAggregate{agg("acme", "u|1", 600, 0), agg("beta", "u2", 600, 0)}
			if err := tr.ReloadUsage(context.Background()); err != nil {
				t.Fatal(err)
			}
			slices.Sort(l.asked)
			if !slices.Equal(l.asked, tc.want) {
				t.Errorf("read the usage of %q, want %q", l.asked, tc.want)
			}
			if name == "two tenants" && (tr.Check("acme", "u|1").Allowed || tr.Check("beta", "u2").Allowed) {
				t.Error("a tenant over its budget is still admitted")
			}
		})
	}
}

// TestRunLimitsReloader_BoundsEachReload: a ledger read that hangs must not
// stop the ceilings from being read again.
func TestRunLimitsReloader_BoundsEachReload(t *testing.T) {
	l := &tenantLedger{fakeStore: fakeStore{limits: []store.TokenLimitRow{{Scope: "operator", HardLimit: i64(500)}}}}
	tr := New(l)
	if err := tr.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	l.unbounded = false
	if err := withReloadTimeout(context.Background(), tr.ReloadUsage); err != nil || l.unbounded {
		t.Errorf("reload = %v, without a deadline = %v; want a bounded read", err, l.unbounded)
	}
}

// countingCounters is a store that keeps the month's totals beside its ledger.
type countingCounters struct {
	countingLedger
	totals   []store.UsageCounterTotal
	asked    []string
	raised   int
	raiseErr error
}

func (c *countingCounters) UsageCounterTotals(_ context.Context, _ time.Time, tenants []string) ([]store.UsageCounterTotal, error) {
	c.asked = tenants
	return c.totals, nil
}

func (c *countingCounters) RaiseUsageCounters(context.Context, time.Time, time.Duration) (bool, error) {
	c.raised++
	return true, c.raiseErr
}

// TestTracker_AUsageReloadReadsTheCounters: with counters in the store the
// ledger is not added up, the carried usage still counts, and a failed
// comparison with the ledger does not stop the reload.
func TestTracker_AUsageReloadReadsTheCounters(t *testing.T) {
	c := &countingCounters{raiseErr: fmt.Errorf("busy"), totals: []store.UsageCounterTotal{{TenantID: "acme", UserID: "u1", Tokens: 400}}}
	c.limits = []store.TokenLimitRow{{TenantID: "acme", Scope: "user", ScopeID: "u1", HardLimit: i64(500)}}
	tr := New(c)
	if err := tr.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.carry = []store.UsageCarryRow{{TenantID: "acme", UserID: "u1", Month: MonthStart(time.Now()), Tokens: 150}}
	seeded := c.usage.Load()
	if err := tr.ReloadUsage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tr.Check("acme", "u1").Allowed {
		t.Error("400 counted and 150 carried of 500: the run was admitted")
	}
	if c.usage.Load() != seeded || c.raised != 1 || !slices.Equal(c.asked, []string{"acme"}) {
		t.Errorf("ledger reads %d, comparisons %d, tenants %q; want 0, 1, [acme]", c.usage.Load()-seeded, c.raised, c.asked)
	}
}
