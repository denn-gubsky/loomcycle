package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The function-key cases (RFC HZ) hold both backends to one meaning of the
// function_key column: it reads back as written, the archive keeps it apart,
// and the report groups and filters by it across the detail and the archive,
// inside one tenant.

// fkRow is a priced ledger row under a function key in a tenant at ts.
func fkRow(tenant, key string, in int, ts time.Time) store.TokenUsageRow {
	return store.TokenUsageRow{RunID: "r_fk_" + tenant, TenantID: tenant, Provider: "p", Model: "m",
		CredentialSource: "operator", InputTokens: in, Cost: float64(in), CostCurrency: "USD", TS: ts, FunctionKey: key}
}

func recordAll(t *testing.T, s store.Store, rows ...store.TokenUsageRow) {
	t.Helper()
	for _, r := range rows {
		if err := s.RecordCallUsage(context.Background(), r); err != nil {
			t.Fatalf("RecordCallUsage(function key %q): %v", r.FunctionKey, err)
		}
	}
}

// tokensByKey reads a report grouped by function key into key → input tokens,
// refusing a key that comes back on two rows of one period and currency.
func tokensByKey(t *testing.T, s store.Store, q store.UsageQuery) map[string]int64 {
	t.Helper()
	q.GroupBy = append([]store.UsageDimension{store.UsageByFunctionKey}, q.GroupBy...)
	rows, err := s.UsageReport(context.Background(), q)
	if err != nil {
		t.Fatalf("UsageReport(%+v): %v", q, err)
	}
	out := map[string]int64{}
	for _, r := range rows {
		out[r.FunctionKey] += r.InputTokens
	}
	return out
}

// testTokenUsageFunctionKeyRoundTrip: a row's function key reads back as
// written, and a row written without one reads back "".
func testTokenUsageFunctionKeyRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := time.Now()
	recordAll(t, s, fkRow("t_fk_rt", "app:project:alpha", 1, now), fkRow("t_fk_rt", "", 2, now))
	got, err := s.TokenUsageForRun(ctx, "r_fk_t_fk_rt")
	if err != nil || len(got) != 2 {
		t.Fatalf("TokenUsageForRun = %d rows, %v; want 2", len(got), err)
	}
	if got[0].FunctionKey != "app:project:alpha" || got[1].FunctionKey != "" {
		t.Errorf("function keys = (%q, %q), want (app:project:alpha, \"\")", got[0].FunctionKey, got[1].FunctionKey)
	}
}

// testUsageArchiveKeepsFunctionKeyApart (TestUsageArchive_KeepsFunctionKeyApart):
// rows of one day that differ only by function key fold into one archive row
// per key — never refused on the archive's key, never merged — and a second
// fold is a no-op.
func testUsageArchiveKeepsFunctionKeyApart(t *testing.T, s store.Store) {
	ctx := context.Background()
	const tenant = "t_fk_archive"
	old := time.Now().Add(-10 * 24 * time.Hour)
	recordAll(t, s,
		fkRow(tenant, "", 1, old),
		fkRow(tenant, "app:project:alpha", 10, old),
		fkRow(tenant, "app:project:alpha", 20, old),
		fkRow(tenant, "app:project:beta", 100, old),
	)
	cutoff := time.Now().Add(-5 * 24 * time.Hour)
	if _, err := s.RollupAndPruneUsage(ctx, cutoff); err != nil {
		t.Fatalf("RollupAndPruneUsage: %v", err)
	}
	if _, err := s.RollupAndPruneUsage(ctx, cutoff); err != nil {
		t.Fatalf("second RollupAndPruneUsage: %v", err)
	}
	sameTotals(t, "archived by function key", tokensByKey(t, s, store.UsageQuery{TenantID: tenant}),
		map[string]int64{"": 1, "app:project:alpha": 30, "app:project:beta": 100})
	rows, err := s.UsageReport(ctx, store.UsageQuery{TenantID: tenant, GroupBy: []store.UsageDimension{store.UsageByFunctionKey},
		Filters: map[store.UsageDimension][]string{store.UsageByFunctionKey: {"app:project:alpha"}}})
	if err != nil || len(rows) != 1 || rows[0].CallCount != 2 || rows[0].Cost != 30 {
		t.Errorf("archived alpha = %+v, %v; want one row of 2 calls costing 30", rows, err)
	}
}

// testUsageReportGroupByFunctionKey (TestUsageReport_GroupByFunctionKey): a
// report grouped by function key carries the key on each row, calls with no
// key form the "" row, top folds the smaller keys into other, and buckets
// split each key by period.
func testUsageReportGroupByFunctionKey(t *testing.T, s store.Store) {
	ctx := context.Background()
	const tenant = "t_fk_group"
	day1, day2 := time.Now().Add(-3*time.Hour).UTC(), time.Now().Add(-27*time.Hour).UTC()
	recordAll(t, s,
		fkRow(tenant, "app:project:alpha", 5, day1),
		fkRow(tenant, "app:project:alpha", 7, day2),
		fkRow(tenant, "app:project:beta", 3, day1),
		fkRow(tenant, "app:project:gamma", 1, day1),
		fkRow(tenant, "", 2, day1),
	)
	sameTotals(t, "by function key", tokensByKey(t, s, store.UsageQuery{TenantID: tenant}),
		map[string]int64{"app:project:alpha": 12, "app:project:beta": 3, "app:project:gamma": 1, "": 2})

	rows, err := s.UsageReport(ctx, store.UsageQuery{TenantID: tenant,
		GroupBy: []store.UsageDimension{store.UsageByFunctionKey}, Top: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[0].FunctionKey != "app:project:alpha" || rows[1].FunctionKey != "app:project:beta" ||
		!rows[2].Other || rows[2].FunctionKey != "" || rows[2].InputTokens != 3 || rows[2].CallCount != 2 {
		t.Errorf("top 2 by function key = %+v, want alpha, beta, then other (3 tokens, 2 calls)", rows)
	}

	bucketed := map[string]int64{}
	rows, err = s.UsageReport(ctx, store.UsageQuery{TenantID: tenant, Bucket: store.UsageBucketDay,
		GroupBy: []store.UsageDimension{store.UsageByFunctionKey},
		Filters: map[store.UsageDimension][]string{store.UsageByFunctionKey: {"app:project:alpha"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Period.IsZero() || r.FunctionKey != "app:project:alpha" {
			t.Fatalf("bucketed row = %+v, want a period and the alpha key", r)
		}
		bucketed[r.Period.Format(time.DateOnly)] += r.InputTokens
	}
	want := map[string]int64{day1.Format(time.DateOnly): 5}
	want[day2.Format(time.DateOnly)] += 7
	sameTotals(t, "alpha by day", bucketed, want)
}

// testUsageReportFilterByFunctionKeyExactMatch
// (TestUsageReport_FilterByFunctionKey_ExactMatch): a function-key filter
// matches the key exactly — not a prefix, not a longer key, not another case —
// and several values are OR'd.
func testUsageReportFilterByFunctionKeyExactMatch(t *testing.T, s store.Store) {
	ctx := context.Background()
	const tenant = "t_fk_filter"
	now := time.Now()
	recordAll(t, s,
		fkRow(tenant, "app:project:alpha", 1, now),
		fkRow(tenant, "app:project:alpha2", 2, now),
		fkRow(tenant, "app:project", 4, now),
		fkRow(tenant, "APP:PROJECT:ALPHA", 8, now),
		fkRow(tenant, "", 16, now),
	)
	total := func(keys ...string) int64 {
		t.Helper()
		rows, err := s.UsageReport(ctx, store.UsageQuery{TenantID: tenant,
			Filters: map[store.UsageDimension][]string{store.UsageByFunctionKey: keys}})
		if err != nil {
			t.Fatalf("UsageReport(function_key=%v): %v", keys, err)
		}
		var n int64
		for _, r := range rows {
			n += r.InputTokens
		}
		return n
	}
	for name, c := range map[string]struct {
		keys []string
		want int64
	}{
		"exact key":             {[]string{"app:project:alpha"}, 1},
		"a prefix is no match":  {[]string{"app:proj"}, 0},
		"the shorter key only":  {[]string{"app:project"}, 4},
		"two keys are OR'd":     {[]string{"app:project:alpha", "app:project:alpha2"}, 3},
		"case is part of a key": {[]string{"APP:PROJECT:ALPHA"}, 8},
		"a key no row carries":  {[]string{"app:project:omega"}, 0},
	} {
		if got := total(c.keys...); got != c.want {
			t.Errorf("%s: function_key=%v = %d tokens, want %d", name, c.keys, got, c.want)
		}
	}
}

// testUsageReportFunctionKeySpansDetailAndArchive
// (TestUsageReport_FunctionKeySpansDetailAndArchive): unlike agent, a report
// by function key reads the archive too, so a key's archived days and its
// recent calls are summed into one figure.
func testUsageReportFunctionKeySpansDetailAndArchive(t *testing.T, s store.Store) {
	ctx := context.Background()
	const tenant = "t_fk_span"
	old := time.Now().Add(-40 * 24 * time.Hour)
	recent := time.Now().Add(-time.Hour)
	recordAll(t, s,
		fkRow(tenant, "app:project:alpha", 100, old),
		fkRow(tenant, "app:project:beta", 1000, old),
		fkRow(tenant, "app:project:alpha", 5, recent),
	)
	if _, err := s.RollupAndPruneUsage(ctx, time.Now().Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	sameTotals(t, "by function key across detail and archive", tokensByKey(t, s, store.UsageQuery{TenantID: tenant}),
		map[string]int64{"app:project:alpha": 105, "app:project:beta": 1000})
	rows, err := s.UsageReport(ctx, store.UsageQuery{TenantID: tenant,
		Filters: map[store.UsageDimension][]string{store.UsageByFunctionKey: {"app:project:alpha"}}})
	if err != nil || len(rows) != 1 || rows[0].InputTokens != 105 || rows[0].CallCount != 2 {
		t.Errorf("function_key=alpha = %+v, %v; want 105 tokens over 2 calls (one archived)", rows, err)
	}
}

// testUsageReportFunctionKeyNeverCrossesTenants
// (TestUsageReport_FunctionKeyNeverCrossesTenants): two tenants using the same
// key never see each other's spend under it, in the detail or the archive.
func testUsageReportFunctionKeyNeverCrossesTenants(t *testing.T, s store.Store) {
	ctx := context.Background()
	const key = "app:project:shared"
	old := time.Now().Add(-40 * 24 * time.Hour)
	recent := time.Now().Add(-time.Hour)
	recordAll(t, s,
		fkRow("t_fk_tenant_a", key, 1, recent), fkRow("t_fk_tenant_a", key, 2, old),
		fkRow("t_fk_tenant_b", key, 40, recent), fkRow("t_fk_tenant_b", key, 80, old),
	)
	if _, err := s.RollupAndPruneUsage(ctx, time.Now().Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for tenant, want := range map[string]int64{"t_fk_tenant_a": 3, "t_fk_tenant_b": 120} {
		rows, err := s.UsageReport(ctx, store.UsageQuery{TenantID: tenant,
			GroupBy: []store.UsageDimension{store.UsageByTenant, store.UsageByFunctionKey},
			Filters: map[store.UsageDimension][]string{store.UsageByFunctionKey: {key}}})
		if err != nil {
			t.Fatal(err)
		}
		var got int64
		for _, r := range rows {
			if r.TenantID != tenant {
				t.Errorf("tenant %s's report holds a row of tenant %s: %+v", tenant, r.TenantID, r)
			}
			got += r.InputTokens
		}
		if got != want {
			t.Errorf("tenant %s under %s = %d tokens, want %d", tenant, key, got, want)
		}
	}
}

// functionKeyUsageTests are the RFC HZ contract cases: the caller's
// function key is kept by the archive, and is a report dimension and an
// exact-match filter across detail and archive. Run appends them, as it
// does the other groups.
func functionKeyUsageTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"TokenUsageFunctionKeyRoundTrip", testTokenUsageFunctionKeyRoundTrip},
		{"UsageArchive_KeepsFunctionKeyApart", testUsageArchiveKeepsFunctionKeyApart},
		{"UsageReport_GroupByFunctionKey", testUsageReportGroupByFunctionKey},
		{"UsageReport_FilterByFunctionKey_ExactMatch", testUsageReportFilterByFunctionKeyExactMatch},
		{"UsageReport_FunctionKeySpansDetailAndArchive", testUsageReportFunctionKeySpansDetailAndArchive},
		{"UsageReport_FunctionKeyNeverCrossesTenants", testUsageReportFunctionKeyNeverCrossesTenants},
	}
}
