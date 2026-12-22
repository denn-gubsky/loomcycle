package postgres

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestMigrate0184_OldRowsReadNoMediaAndDownDropsTheColumns — rows written at
// schema version 183 read back with no pieces and no record after migrating
// up; migrating down drops the columns and keeps the rows; up again works.
func TestMigrate0184_OldRowsReadNoMediaAndDownDropsTheColumns(t *testing.T) {
	dsn := pgDSNFromEnv(t)
	ctx := context.Background()
	schema := uniqueSchemaName(t)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`) }()
	storeDSN := appendOption(dsn, "search_path", schema+",public")

	m, err := newMigrator(storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMigrator(m)
	if err := m.Migrate(183); err != nil {
		t.Fatalf("migrate to 183: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO token_usage (run_id, tenant_id, provider, model, credential_source, input_tokens, ts) VALUES ('r', 't', 'p', 'm', 'operator', 7, now())`,
		`INSERT INTO file_provenance (tenant_id, volume, path, sha256, source, created_at) VALUES ('t', 'docs', 'a', 'x', 'run', now())`,
	} {
		if _, err := admin.Exec(ctx, `SET search_path TO `+schema+`,public; `+q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	st, err := Open(ctx, Config{DSN: storeDSN, MaxOpenConns: 4, AutoMigrate: true})
	if err != nil {
		t.Fatalf("Open (migrating up from 183): %v", err)
	}
	defer st.Close()
	if got, err := st.TokenUsageForRun(ctx, "r"); err != nil || len(got) != 1 || got[0].Pieces != 0 || got[0].InputTokens != 7 {
		t.Errorf("old ledger row = %+v, %v", got, err)
	}
	if got, err := st.FileProvenanceGet(ctx, "t", "docs", "a"); err != nil || got.Generated != nil || got.SHA256 != "x" {
		t.Errorf("old provenance row = %+v, %v", got, err)
	}
	if err := st.FileProvenancePut(ctx, store.FileProvenanceRow{TenantID: "t", Volume: "docs", Path: "b", SHA256: "y",
		Source: store.FileProvenanceSourceGenerated, Generated: &store.GeneratedRecord{Profile: "photo", Model: "z"}}); err != nil {
		t.Fatal(err)
	}

	columns := func() (n int) {
		t.Helper()
		if err := admin.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = $1
			AND (column_name = 'pieces' OR (table_name = 'file_provenance' AND column_name LIKE 'generated%'))`, schema).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := columns(); n != 5 {
		t.Errorf("columns after up = %d, want 5", n)
	}
	if err := m.Migrate(183); err != nil {
		t.Fatalf("migrate down: %v", err)
	}
	var rows int
	if err := admin.QueryRow(ctx, `SELECT COUNT(*) FROM `+schema+`.file_provenance`).Scan(&rows); err != nil || rows != 2 || columns() != 0 {
		t.Errorf("after down: %d rows (%v), %d columns; want 2 and 0", rows, err, columns())
	}
	if err := m.Up(); err != nil || columns() != 5 {
		t.Errorf("up again: %v, %d columns", err, columns())
	}
}
