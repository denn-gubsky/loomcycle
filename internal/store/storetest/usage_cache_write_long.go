package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// cacheWriteLongTests hold both backends to the long-TTL cache-write count
// (RFC IL P1): it reads back from the run summary, the per-call ledger, the
// archive the ledger is pruned into, and a restored snapshot.
func cacheWriteLongTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"CacheWriteLongTokensOnRunSummary", testCacheWriteLongTokensOnRunSummary},
		{"CacheWriteLongTokensOnLedgerAndArchive", testCacheWriteLongTokensOnLedgerAndArchive},
	}
}

func testCacheWriteLongTokensOnRunSummary(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "t", "default", "")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cache_long"})
	if err != nil {
		t.Fatal(err)
	}
	usage := store.Usage{InputTokens: 28, OutputTokens: 9, CacheCreationTokens: 300,
		CacheReadTokens: 15600, CacheWriteLongTokens: 200, Model: "m", Provider: "anthropic"}
	if err := s.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", usage, ""); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CacheWriteLongTokens != 200 || got.CacheCreationTokens != 300 || got.CacheReadTokens != 15600 {
		t.Errorf("run usage = (write %d, long %d, read %d), want (300, 200, 15600)",
			got.CacheCreationTokens, got.CacheWriteLongTokens, got.CacheReadTokens)
	}

	// A snapshot restore keeps the count.
	restored := got
	restored.ID = run.ID + "_restored"
	restored.AgentID = "a_cache_long_restored"
	if ok, err := s.SnapshotRestoreRun(ctx, restored); err != nil || !ok {
		t.Fatalf("SnapshotRestoreRun = %v, %v", ok, err)
	}
	back, err := s.GetRun(ctx, restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.CacheWriteLongTokens != 200 {
		t.Errorf("restored run long writes = %d, want 200", back.CacheWriteLongTokens)
	}
}

func testCacheWriteLongTokensOnLedgerAndArchive(t *testing.T, s store.Store) {
	ctx := context.Background()
	old := time.Now().Add(-10 * 24 * time.Hour)
	mk := func(iter, long int, ts time.Time) store.TokenUsageRow {
		return store.TokenUsageRow{RunID: "r_cache_long", TenantID: "A", Iteration: iter,
			Provider: "anthropic", Model: "m", CredentialSource: "operator",
			InputTokens: 10, CacheCreationTokens: long + 5, CacheWriteLongTokens: long,
			Cost: 0.1, CostCurrency: "USD", TS: ts}
	}
	for _, r := range []store.TokenUsageRow{mk(0, 100, old), mk(1, 40, old), mk(2, 7, time.Now())} {
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.TokenUsageForRun(ctx, "r_cache_long")
	if err != nil || len(rows) != 3 {
		t.Fatalf("TokenUsageForRun = %d rows, %v; want 3", len(rows), err)
	}
	if rows[0].CacheWriteLongTokens != 100 || rows[2].CacheWriteLongTokens != 7 {
		t.Errorf("ledger long writes = %d, %d; want 100, 7", rows[0].CacheWriteLongTokens, rows[2].CacheWriteLongTokens)
	}
	report := func() store.UsageAggregate {
		t.Helper()
		rep, err := s.UsageReport(ctx, store.UsageQuery{GroupBy: []store.UsageDimension{store.UsageByTenant}})
		if err != nil || len(rep) != 1 {
			t.Fatalf("UsageReport = %+v, %v; want one row", rep, err)
		}
		return rep[0]
	}
	if a := report(); a.CacheWriteLongTokens != 147 || a.CacheCreationTokens != 162 {
		t.Errorf("report = (write %d, long %d), want (162, 147)", a.CacheCreationTokens, a.CacheWriteLongTokens)
	}
	// Pruned into the archive, the two old rows still count.
	if _, err := s.RollupAndPruneUsage(ctx, time.Now().Add(-5*24*time.Hour)); err != nil {
		t.Fatalf("RollupAndPruneUsage: %v", err)
	}
	if a := report(); a.CacheWriteLongTokens != 147 || a.CacheCreationTokens != 162 {
		t.Errorf("report after prune = (write %d, long %d), want (162, 147)", a.CacheCreationTokens, a.CacheWriteLongTokens)
	}
}
