package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// archiveByFunctionKey reads one tenant's archived input tokens per function
// key, refusing two rows of one key in the tenant's (single) day bucket.
func archiveByFunctionKey(t *testing.T, pool *pgxpool.Pool, tenant string) map[string]int64 {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT function_key, input_tokens FROM usage_archive WHERE tenant_id = $1`, tenant)
	if err != nil {
		t.Fatalf("read usage_archive: %v", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var in int64
		if err := rows.Scan(&k, &in); err != nil {
			t.Fatal(err)
		}
		if _, dup := out[k]; dup {
			t.Fatalf("two archive rows for function key %q in one day bucket", k)
		}
		out[k] = in
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestMigrate0163_OldUsageRowsReadNoKeyAndTheArchiveKeysByFunctionKey — ledger
// and archive rows written at schema version 162 read back with no function
// key after migrating up; a later fold under a key on the same day and
// dimensions as an archived row lands beside it. Migrating down folds the keys
// of a day back into one row so the old key can return, and going up again
// works.
func TestMigrate0163_OldUsageRowsReadNoKeyAndTheArchiveKeysByFunctionKey(t *testing.T) {
	dsn := pgDSNFromEnv(t)
	ctx := context.Background()
	schema := uniqueSchemaName(t)

	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("dial postgres: %v", err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	defer func() { _, _ = admin.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`) }()
	storeDSN := appendOption(dsn, "search_path", schema+",public")

	m, err := newMigrator(storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(162); err != nil {
		closeMigrator(m)
		t.Fatalf("migrate to 162: %v", err)
	}
	closeMigrator(m)

	old := time.Now().UTC().Add(-10 * 24 * time.Hour)
	bucket := time.Date(old.Year(), old.Month(), old.Day(), 0, 0, 0, 0, time.UTC)
	seed, err := pgxpool.New(ctx, storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO token_usage (run_id, tenant_id, provider, model, credential_source, input_tokens, ts)
		  VALUES ('r-old', 't-fk', 'p', 'm', 'operator', 7, now())`, nil},
		{`INSERT INTO usage_archive (period_start, tenant_id, user_id, provider, model, credential_source, input_tokens, cost, cost_currency, call_count)
		  VALUES ($1, 't-fk', '', 'p', 'm', 'operator', 40, 1.5, 'USD', 4)`, []any{bucket}},
	} {
		if _, err := seed.Exec(ctx, q.sql, q.args...); err != nil {
			seed.Close()
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	seed.Close()

	st, err := Open(ctx, Config{DSN: storeDSN, MaxOpenConns: 4, AutoMigrate: true})
	if err != nil {
		t.Fatalf("Open (migrating up from 162): %v", err)
	}
	defer st.Close()

	got, err := st.TokenUsageForRun(ctx, "r-old")
	if err != nil || len(got) != 1 || got[0].FunctionKey != "" {
		t.Fatalf("legacy ledger row after upgrade = %+v, %v; want no function key", got, err)
	}
	var idx int
	if err := st.pool.QueryRow(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE schemaname = $1 AND indexname = 'token_usage_tenant_function_key_ts'`,
		schema).Scan(&idx); err != nil || idx != 1 {
		t.Fatalf("token_usage_tenant_function_key_ts after upgrade = %d, %v; want it present", idx, err)
	}

	for _, r := range []store.TokenUsageRow{
		{RunID: "r-alpha", InputTokens: 500, Cost: 0.5, CostCurrency: "USD", FunctionKey: "app:project:alpha"},
		{RunID: "r-none", InputTokens: 2},
	} {
		r.TenantID, r.Provider, r.Model, r.CredentialSource, r.TS = "t-fk", "p", "m", "operator", old
		if err := st.RecordCallUsage(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.RollupAndPruneUsage(ctx, time.Now().Add(-5*24*time.Hour)); err != nil {
		t.Fatalf("RollupAndPruneUsage on the upgraded schema: %v", err)
	}
	if a := archiveByFunctionKey(t, st.pool, "t-fk"); len(a) != 2 || a[""] != 42 || a["app:project:alpha"] != 500 {
		t.Errorf("archive after folding into the upgraded table = %v, want {\"\": 42, alpha: 500}", a)
	}

	down, err := newMigrator(storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMigrator(down)
	if err := down.Migrate(162); err != nil {
		t.Fatalf("migrate down to 162: %v", err)
	}
	var rows, calls, tokens int64
	var cost float64
	var currency string
	if err := st.pool.QueryRow(ctx, `SELECT COUNT(*), SUM(call_count), SUM(input_tokens), SUM(cost), MAX(cost_currency)
		FROM usage_archive WHERE tenant_id = 't-fk'`).Scan(&rows, &calls, &tokens, &cost, &currency); err != nil {
		t.Fatalf("read the folded archive: %v", err)
	}
	if rows != 1 || calls != 6 || tokens != 542 || cost != 2 || currency != "USD" {
		t.Errorf("archive after down = (rows %d, calls %d, tokens %d, cost %v %s), want (1, 6, 542, 2 USD)",
			rows, calls, tokens, cost, currency)
	}
	if err := down.Up(); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
	if a := archiveByFunctionKey(t, st.pool, "t-fk"); len(a) != 1 || a[""] != 542 {
		t.Errorf("archive after down + up = %v, want the one folded row under no key", a)
	}
}
