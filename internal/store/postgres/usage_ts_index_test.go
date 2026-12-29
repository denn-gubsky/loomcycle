package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The token-limit reload that counts every tenant reads the month from the
// ledger with no tenant in its WHERE, once a minute on every replica. An index
// that starts with ts must be able to serve it. Sequential scans are turned
// off for the plan: on an empty table the planner would choose one anyway.
func TestUsageReport_AllTenantMonthReadCanUseTheTimeIndex(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s, ok := fix.store.(*Store)
	if !ok {
		t.Fatalf("fixture store is %T", fix.store)
	}
	ctx := context.Background()

	query, args, err := store.BuildUsageReportQuery(store.UsageQuery{
		From:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		GroupBy: []store.UsageDimension{store.UsageByTenant, store.UsageByUser},
	}, pgUsageDialect)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(plan, "\n")
	t.Log("\n" + got)
	if !strings.Contains(got, "token_usage_ts ") {
		t.Errorf("the month read cannot use an index on token_usage.ts:\n%s", got)
	}
}
