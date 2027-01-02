package postgres

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/limits"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func usageCounterStore(t *testing.T) *Store {
	t.Helper()
	fix := freshSchema(t, pgDSNFromEnv(t))
	t.Cleanup(fix.cleanup)
	return fix.store.(*Store)
}

func counterTotals(t *testing.T, s *Store, month time.Time, tenants ...string) map[limits.UsageKey]int64 {
	t.Helper()
	rows, err := s.UsageCounterTotals(context.Background(), month, tenants)
	if err != nil {
		t.Fatal(err)
	}
	out := map[limits.UsageKey]int64{}
	for _, r := range rows {
		if r.Tokens != 0 {
			out[limits.UsageKey{TenantID: r.TenantID, UserID: r.UserID}] = r.Tokens
		}
	}
	return out
}

func usageRow(tenant, user string, ts time.Time, tokens int) store.TokenUsageRow {
	return store.TokenUsageRow{RunID: "r", TenantID: tenant, UserID: user, Provider: "p", Model: "m",
		CredentialSource: "operator", InputTokens: tokens - 3, OutputTokens: 1, CacheCreationTokens: 1, CacheReadTokens: 1, TS: ts}
}

// TestUsageCounters_EqualTheLedger: what the replicas record at the same time is
// counted once each, by month, and is what adding up the ledger gives.
func TestUsageCounters_EqualTheLedger(t *testing.T) {
	a := usageCounterStore(t)
	b := &Store{pool: a.pool, replicaID: "b", nowFn: time.Now}
	ctx := context.Background()
	month := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for i := range 40 {
		s := []*Store{a, b}[i%2]
		wg.Go(func() {
			for _, r := range []store.TokenUsageRow{
				usageRow("acme", "u1", month.Add(time.Duration(i)*time.Hour), 10),
				usageRow("acme", "", month.Add(time.Hour), 5),
				usageRow("beta", "u1", month, 7),
				usageRow("acme", "u1", month.Add(-time.Second), 1000),
				usageRow("acme", "u2", month, 3),
			} {
				if err := s.RecordCallUsage(ctx, r); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	want, err := limits.MonthToDate(ctx, a, month)
	if err != nil {
		t.Fatal(err)
	}
	got := counterTotals(t, a, month, "")
	for k, tokens := range map[limits.UsageKey]int64{{TenantID: "acme", UserID: "u1"}: 400, {TenantID: "acme"}: 200,
		{TenantID: "beta", UserID: "u1"}: 280, {TenantID: "acme", UserID: "u2"}: 120} {
		if got[k] != tokens || want[k] != tokens {
			t.Errorf("%+v: counters %d, ledger %d, want %d", k, got[k], want[k], tokens)
		}
	}
	if only := counterTotals(t, a, month, "beta"); len(only) != 1 {
		t.Errorf("asked for one tenant, got %v", only)
	}
	// A refused ledger row leaves no count.
	bad := usageRow("acme", "u9", month, 9)
	bad.Purpose = "no such purpose"
	if err := a.RecordCallUsage(ctx, bad); err == nil {
		t.Error("an unknown purpose was recorded")
	}
	if n := counterTotals(t, a, month, "acme")[limits.UsageKey{TenantID: "acme", UserID: "u9"}]; n != 0 {
		t.Errorf("a refused call was counted: %d", n)
	}
}

// TestUsageCounters_AreRaisedToTheLedger: calls that only the ledger has (an
// older binary's) are added once, also when they were archived and while calls
// are being recorded, and a comparison is not repeated before it is due.
func TestUsageCounters_AreRaisedToTheLedger(t *testing.T) {
	s := usageCounterStore(t)
	ctx := context.Background()
	month := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	record := func(r store.TokenUsageRow) {
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Error(err)
		}
	}
	forget := func() { // as if an older binary had recorded them
		if _, err := s.pool.Exec(ctx, `DELETE FROM usage_counters WHERE replica_id <> ''`); err != nil {
			t.Fatal(err)
		}
	}
	record(usageRow("acme", "u1", month.Add(time.Hour), 100))
	record(usageRow("acme", "u1", month.AddDate(0, 1, 0), 1000)) // next month's
	record(usageRow("acme", "u1", month.AddDate(0, -3, 0), 1000))
	if _, err := s.RollupAndPruneUsage(ctx, month.AddDate(0, 0, 2)); err != nil {
		t.Fatal(err)
	}
	forget()
	record(usageRow("acme", "u1", month.AddDate(0, 0, 3), 10))

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { record(usageRow("acme", "u1", month.AddDate(0, 0, 4), 10)) })
		wg.Go(func() {
			if _, err := s.RaiseUsageCounters(ctx, month, 0); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	key := limits.UsageKey{TenantID: "acme", UserID: "u1"}
	if _, err := s.RaiseUsageCounters(ctx, month, 0); err != nil {
		t.Fatal(err)
	}
	if n := counterTotals(t, s, month, "acme")[key]; n != 310 {
		t.Errorf("counted %d, want the ledger's 310", n)
	}
	if done, err := s.RaiseUsageCounters(ctx, month, time.Hour); done || err != nil {
		t.Errorf("compared again before it was due: %v %v", done, err)
	}
	var old int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM usage_counters WHERE month < $1`, month.AddDate(0, -1, 0)).Scan(&old); err != nil || old != 0 {
		t.Errorf("%d rows of older months are left, %v", old, err)
	}
}

// TestUsageCounters_TheReloadReadsThem: a tracker over this store learns what
// another replica spent from the counters.
func TestUsageCounters_TheReloadReadsThem(t *testing.T) {
	s := usageCounterStore(t)
	ctx := context.Background()
	hard := int64(500)
	if err := s.TokenLimitPut(ctx, store.TokenLimitRow{TenantID: "acme", Scope: "tenant", HardLimit: &hard}); err != nil {
		t.Fatal(err)
	}
	tr := limits.New(s)
	if err := tr.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	other := &Store{pool: s.pool, replicaID: "other", nowFn: time.Now}
	if err := other.RecordCallUsage(ctx, usageRow("acme", "u1", time.Now(), 600)); err != nil {
		t.Fatal(err)
	}
	// Without its ledger row, only the counter can tell.
	if _, err := s.pool.Exec(ctx, `DELETE FROM token_usage`); err != nil {
		t.Fatal(err)
	}
	if err := tr.ReloadUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if tr.Check("acme", "u1").Allowed {
		t.Error("600 of 500 spent through another replica, and a run is still admitted")
	}
}

// TestUsageCounters_Bench prints what a reload and a ledger write cost over a
// month of a million calls. LOOMCYCLE_USAGE_BENCH=1 runs it.
func TestUsageCounters_Bench(t *testing.T) {
	if os.Getenv("LOOMCYCLE_USAGE_BENCH") == "" {
		t.Skip("LOOMCYCLE_USAGE_BENCH is not set")
	}
	s := usageCounterStore(t)
	ctx := context.Background()
	month := usageMonth(time.Now())
	if _, err := s.pool.Exec(ctx, `INSERT INTO token_usage (run_id, tenant_id, user_id, provider, model, credential_source, input_tokens, ts)
		SELECT 'r'||g, 't'||(g%100), 'u'||(g%5000), 'p', 'm', 'operator', 100, $1::timestamptz + (g||' ms')::interval FROM generate_series(1,1000000) g`, month); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `ANALYZE token_usage`); err != nil {
		t.Fatal(err)
	}
	timed := func(what string, n int, f func() error) {
		start := time.Now()
		for range n {
			if err := f(); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("%s: %v", what, time.Since(start)/time.Duration(n))
	}
	timed("raise the counters", 1, func() error { _, err := s.RaiseUsageCounters(ctx, month, 0); return err })
	timed("compare again", 3, func() error { _, err := s.RaiseUsageCounters(ctx, month, 0); return err })
	timed("sum the ledger", 5, func() error { _, err := limits.MonthToDate(ctx, s, month); return err })
	timed("sum the counters", 5, func() error { _, err := s.UsageCounterTotals(ctx, month, []string{""}); return err })
	timed("sum one tenant's counters", 20, func() error { _, err := s.UsageCounterTotals(ctx, month, []string{"t1"}); return err })
	timed("record a call", 2000, func() error { return s.RecordCallUsage(ctx, usageRow("t1", "u1", time.Now(), 10)) })
}
