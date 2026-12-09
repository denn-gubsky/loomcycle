package postgres

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestMigrate0159_WorkspaceExposureFluidDesignUpDownRoundTrips: migrating to
// 0159 adds workspace_exposures.fluid_design with NULL for a surface written
// before it (no design, RFC HM Amendment 4) and its tree untouched, the up
// file applied a second time is a no-op, down drops it, and up again adds it
// back.
func TestMigrate0159_WorkspaceExposureFluidDesignUpDownRoundTrips(t *testing.T) {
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

	migrateTo := func(v uint) {
		t.Helper()
		m, err := newMigrator(storeDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer closeMigrator(m)
		if err := m.Migrate(v); err != nil {
			t.Fatalf("migrate to %d: %v", v, err)
		}
	}
	hasColumn := func() bool {
		t.Helper()
		var n int
		if err := admin.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = 'workspace_exposures' AND column_name = 'fluid_design'`, schema).Scan(&n); err != nil {
			t.Fatalf("look for the column: %v", err)
		}
		return n == 1
	}

	migrateTo(158)
	if hasColumn() {
		t.Fatal("at 158: workspace_exposures.fluid_design exists already")
	}
	const tree = `{"rev":1,"root":{"id":"a","type":"text"}}`
	if _, err := admin.Exec(ctx, `INSERT INTO `+schema+`.workspace_exposures (id, tenant_id, user_id, workspace_id, port, created_at, last_used_at, fluid_tree)
		VALUES ('ex_old', 'acme', 'alice', 'ws1', 8790, now(), now(), $1)`, tree); err != nil {
		t.Fatalf("write a row before 0159: %v", err)
	}
	migrateTo(159)
	if !hasColumn() {
		t.Fatal("at 159: no workspace_exposures.fluid_design column")
	}
	var design, gotTree *string
	if err := admin.QueryRow(ctx, `SELECT fluid_design, fluid_tree FROM `+schema+`.workspace_exposures WHERE id = 'ex_old'`).Scan(&design, &gotTree); err != nil || design != nil {
		t.Fatalf("a row from before 0159 has fluid_design %v, %v; want NULL", design, err)
	}
	if gotTree == nil || *gotTree != tree {
		t.Fatalf("a row from before 0159 has fluid_tree %v; want it kept", gotTree)
	}
	up, err := os.ReadFile("migrations/0159_workspace_exposure_fluid_design.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A failed second up must not leave the transaction holding the table:
	// the deferred DROP SCHEMA would wait on it for ever.
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL search_path TO `+schema); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, string(up)); err != nil {
		t.Fatalf("apply 0159 a second time: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if !hasColumn() {
		t.Fatal("after a second up: no workspace_exposures.fluid_design column")
	}
	migrateTo(158)
	if hasColumn() {
		t.Fatal("down to 158: workspace_exposures.fluid_design is left")
	}
	migrateTo(159)
	if !hasColumn() {
		t.Fatal("up again: no workspace_exposures.fluid_design column")
	}
}
