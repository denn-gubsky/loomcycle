package postgres

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// seedUsageBacklog writes n ledger rows, one second apart from start, and one
// newer row of the tenant "newest" that the rollup reaches last.
func seedUsageBacklog(t *testing.T, s *Store, n int, start time.Time) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(), `
		INSERT INTO token_usage (run_id, tenant_id, provider, model, credential_source, input_tokens, cost, cost_currency, ts)
		SELECT 'r_backlog', CASE WHEN i = $1::int THEN 'newest' ELSE 'bulk' END, 'p', 'm', 'operator', i, 1, 'USD',
		       $2::timestamptz + i * interval '1 second'
		FROM generate_series(0, $1::int) AS i`, n, start); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func usageTotals(t *testing.T, s *Store) (calls, tokens int64, cost float64, detail int) {
	t.Helper()
	ctx := context.Background()
	rep, err := s.UsageReport(ctx, store.UsageQuery{GroupBy: []store.UsageDimension{store.UsageByTenant}})
	if err != nil {
		t.Fatalf("UsageReport: %v", err)
	}
	for _, a := range rep {
		calls, tokens, cost = calls+int64(a.CallCount), tokens+int64(a.InputTokens), cost+a.Cost
	}
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM token_usage`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	return calls, tokens, cost, detail
}

// A backlog larger than one batch keeps what it did when a later batch fails,
// and the next call finishes the rest: at every point each ledger row is
// counted once, in the detail or in the archive.
func TestRollupAndPruneUsage_KeepsFinishedBatchesWhenALaterOneFails(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	ctx := context.Background()

	const n = 2*store.UsageRollupBatch + 100 // plus the "newest" row: three batches
	seedUsageBacklog(t, s, n, time.Now().Add(-60*24*time.Hour))
	wantCalls, wantTokens, wantCost, _ := usageTotals(t, s)
	if wantCalls != n+1 {
		t.Fatalf("fixture reports %d calls, want %d", wantCalls, n+1)
	}
	if _, err := s.pool.Exec(ctx, `
		CREATE FUNCTION refuse_newest() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'refused by the test'; END $$;
		CREATE TRIGGER refuse_newest BEFORE INSERT ON usage_archive
			FOR EACH ROW WHEN (NEW.tenant_id = 'newest') EXECUTE FUNCTION refuse_newest()`); err != nil {
		t.Fatal(err)
	}

	cutoff := time.Now().Add(-30 * 24 * time.Hour)
	pruned, err := s.RollupAndPruneUsage(ctx, cutoff)
	if err == nil {
		t.Fatal("the rollup succeeded though its last batch was refused")
	}
	if pruned != 2*store.UsageRollupBatch {
		t.Errorf("pruned = %d beside the error, want the two finished batches (%d)", pruned, 2*store.UsageRollupBatch)
	}
	calls, tokens, cost, detail := usageTotals(t, s)
	if detail != 101 {
		t.Errorf("%d detail rows left, want 101: the finished batches were not kept", detail)
	}
	if calls != wantCalls || tokens != wantTokens || cost != wantCost {
		t.Errorf("after the failure: calls=%d tokens=%d cost=%v, want %d, %d, %v", calls, tokens, cost, wantCalls, wantTokens, wantCost)
	}

	if _, err := s.pool.Exec(ctx, `DROP TRIGGER refuse_newest ON usage_archive; DROP FUNCTION refuse_newest()`); err != nil {
		t.Fatal(err)
	}
	if pruned, err = s.RollupAndPruneUsage(ctx, cutoff); err != nil || pruned != 101 {
		t.Fatalf("the next rollup = %d, %v; want the remaining 101", pruned, err)
	}
	calls, tokens, cost, detail = usageTotals(t, s)
	if detail != 0 || calls != wantCalls || tokens != wantTokens || cost != wantCost {
		t.Errorf("at the end: detail=%d calls=%d tokens=%d cost=%v, want 0, %d, %d, %v", detail, calls, tokens, cost, wantCalls, wantTokens, wantCost)
	}
}

// Rollups that overlap (a replica without the sweeper's lock) and calls being
// recorded meanwhile, dated before the cutoff, count every row once.
func TestRollupAndPruneUsage_OverlappingRollupsCountEachRowOnce(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	ctx := context.Background()

	const n, late = 2 * store.UsageRollupBatch, 200
	start := time.Now().Add(-60 * 24 * time.Hour)
	seedUsageBacklog(t, s, n, start)
	_, wantTokens, _, _ := usageTotals(t, s)
	cutoff := time.Now().Add(-30 * 24 * time.Hour)

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.RollupAndPruneUsage(ctx, cutoff); err != nil {
				t.Errorf("RollupAndPruneUsage: %v", err)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < late; i++ {
			if err := s.RecordCallUsage(ctx, store.TokenUsageRow{RunID: "r_late", TenantID: "bulk", Provider: "p", Model: "m",
				CredentialSource: "operator", InputTokens: 1, Cost: 1, CostCurrency: "USD", TS: start}); err != nil {
				t.Errorf("RecordCallUsage: %v", err)
			}
		}
	}()
	wg.Wait()
	calls, tokens, _, _ := usageTotals(t, s)
	if calls != n+1+late || tokens != wantTokens+late {
		t.Errorf("calls=%d tokens=%d, want %d, %d", calls, tokens, n+1+late, wantTokens+late)
	}
}
