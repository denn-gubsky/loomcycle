package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The token-limit reload that counts every tenant (an operator ceiling, a
// shared-tenant ceiling, or many budgeted tenants) reads the month from the
// ledger with no tenant in its WHERE, once a minute on every replica. It must
// have an index that starts with ts. Planned on the report builder's own SQL,
// so the check follows the query if it changes.
func TestUsageReport_AllTenantMonthReadUsesTheTimeIndex(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	query, args, err := store.BuildUsageReportQuery(store.UsageQuery{
		From:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		GroupBy: []store.UsageDimension{store.UsageByTenant, store.UsageByUser},
	}, sqliteUsageDialect)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "USING INDEX token_usage_ts (ts>?)") {
		t.Errorf("the month read does not use an index on token_usage.ts:\n%s", strings.Join(plan, "\n"))
	}
}
