package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// originUsageTests hold both backends to one meaning of the usage row's
// origin (RFC IO §5.1): it reads back as written, an unknown one is refused,
// and the archive keeps a program's calls apart from the run's own.
func originUsageTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"Usage_OriginRoundTripsBothStores", testUsageOriginRoundTripsBothStores},
		{"UsageArchive_KeepsOriginApart", testUsageArchiveKeepsOriginApart},
	}
}

func originRow(run, origin string, iter, in int, ts time.Time) store.TokenUsageRow {
	return store.TokenUsageRow{RunID: run, TenantID: "t_origin", Iteration: iter, Provider: "p", Model: "m",
		CredentialSource: "operator", InputTokens: in, Cost: float64(in), CostCurrency: "USD", TS: ts, Origin: origin}
}

// testUsageOriginRoundTripsBothStores: a row's origin reads back as written,
// a row written without one reads back "", and an origin that is not one of
// the fixed values is refused before it is stored.
func testUsageOriginRoundTripsBothStores(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now()
	for _, r := range []store.TokenUsageRow{originRow("r_origin_rt", store.UsageOriginApp, 0, 1, now), originRow("r_origin_rt", "", 1, 2, now)} {
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Fatalf("RecordCallUsage(origin %q): %v", r.Origin, err)
		}
	}
	got, err := s.TokenUsageForRun(ctx, "r_origin_rt")
	if err != nil || len(got) != 2 {
		t.Fatalf("TokenUsageForRun = %d rows, %v; want 2", len(got), err)
	}
	if got[0].Origin != store.UsageOriginApp || got[1].Origin != "" {
		t.Errorf("origins = (%q, %q), want (app, \"\")", got[0].Origin, got[1].Origin)
	}
	if err := s.RecordCallUsage(ctx, originRow("r_origin_bad", "model", 0, 1, now)); err == nil {
		t.Error("RecordCallUsage with origin \"model\" succeeded, want it refused")
	}
	if rows, _ := s.TokenUsageForRun(ctx, "r_origin_bad"); len(rows) != 0 {
		t.Errorf("a refused row was stored: %+v", rows)
	}
}

// testUsageArchiveKeepsOriginApart: rows of one day that differ only by
// origin fold into the archive without one refusing the other on the
// archive's key, a second fold is a no-op, and the report's totals hold.
func testUsageArchiveKeepsOriginApart(t *testing.T, s store.Store) {
	ctx := context.Background()
	old := time.Now().Add(-10 * 24 * time.Hour)
	for i, r := range []store.TokenUsageRow{
		originRow("r_origin_arch", "", 0, 1, old),
		originRow("r_origin_arch", store.UsageOriginApp, 1, 10, old),
		originRow("r_origin_arch", store.UsageOriginApp, 2, 20, old),
	} {
		if err := s.RecordCallUsage(ctx, r); err != nil {
			t.Fatalf("RecordCallUsage #%d: %v", i, err)
		}
	}
	cutoff := time.Now().Add(-5 * 24 * time.Hour)
	for pass := 1; pass <= 2; pass++ {
		if _, err := s.RollupAndPruneUsage(ctx, cutoff); err != nil {
			t.Fatalf("RollupAndPruneUsage pass %d: %v", pass, err)
		}
	}
	rows, err := s.UsageReport(ctx, store.UsageQuery{TenantID: "t_origin"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("UsageReport = %+v, %v; want one row", rows, err)
	}
	if rows[0].InputTokens != 31 || rows[0].CallCount != 3 || rows[0].Cost != 31 {
		t.Errorf("archived totals = %d tokens, %d calls, cost %v; want 31, 3, 31", rows[0].InputTokens, rows[0].CallCount, rows[0].Cost)
	}
}
