package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A backlog larger than one batch keeps what it did when a later batch fails,
// and the next call finishes the rest: at every point each ledger row is
// counted once, in the detail or in the archive. Mirrors the postgres test.
func TestRollupAndPruneUsage_KeepsFinishedBatchesWhenALaterOneFails(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// n rows a second apart, then one newer row of the tenant "newest", which
	// the rollup reaches last. Three batches.
	const n = 2*store.UsageRollupBatch + 100
	if _, err := s.db.ExecContext(ctx, `
		WITH RECURSIVE seq(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM seq WHERE i < ?)
		INSERT INTO token_usage (run_id, tenant_id, provider, model, credential_source, input_tokens, cost, cost_currency, ts)
		SELECT 'r_backlog', CASE WHEN i = ? THEN 'newest' ELSE 'bulk' END, 'p', 'm', 'operator', i, 1, 'USD', ? + i * 1000000000
		FROM seq`, n, n, time.Now().Add(-60*24*time.Hour).UnixNano()); err != nil {
		t.Fatalf("seed: %v", err)
	}
	totals := func() (calls, tokens int64, cost float64, detail int) {
		t.Helper()
		rep, err := s.UsageReport(ctx, store.UsageQuery{GroupBy: []store.UsageDimension{store.UsageByTenant}})
		if err != nil {
			t.Fatalf("UsageReport: %v", err)
		}
		for _, a := range rep {
			calls, tokens, cost = calls+int64(a.CallCount), tokens+int64(a.InputTokens), cost+a.Cost
		}
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM token_usage`).Scan(&detail); err != nil {
			t.Fatal(err)
		}
		return calls, tokens, cost, detail
	}
	wantCalls, wantTokens, wantCost, _ := totals()
	if wantCalls != n+1 {
		t.Fatalf("fixture reports %d calls, want %d", wantCalls, n+1)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER refuse_newest BEFORE INSERT ON usage_archive
		WHEN NEW.tenant_id = 'newest' BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`); err != nil {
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
	calls, tokens, cost, detail := totals()
	if detail != 101 {
		t.Errorf("%d detail rows left, want 101: the finished batches were not kept", detail)
	}
	if calls != wantCalls || tokens != wantTokens || cost != wantCost {
		t.Errorf("after the failure: calls=%d tokens=%d cost=%v, want %d, %d, %v", calls, tokens, cost, wantCalls, wantTokens, wantCost)
	}

	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER refuse_newest`); err != nil {
		t.Fatal(err)
	}
	if pruned, err = s.RollupAndPruneUsage(ctx, cutoff); err != nil || pruned != 101 {
		t.Fatalf("the next rollup = %d, %v; want the remaining 101", pruned, err)
	}
	calls, tokens, cost, detail = totals()
	if detail != 0 || calls != wantCalls || tokens != wantTokens || cost != wantCost {
		t.Errorf("at the end: detail=%d calls=%d tokens=%d cost=%v, want 0, %d, %d, %v", detail, calls, tokens, cost, wantCalls, wantTokens, wantCost)
	}
}
