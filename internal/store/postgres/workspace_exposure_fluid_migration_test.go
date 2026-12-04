package postgres

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestMigrate0153_WorkspaceExposureFluidUpDownRoundTrips: migrating to 0153
// adds workspace_exposures.fluid_tree with NULL for a page exposed before it
// (not a surface, RFC HM P1), the up file applied a second time is a no-op,
// down drops it, and up again adds it back.
func TestMigrate0153_WorkspaceExposureFluidUpDownRoundTrips(t *testing.T) {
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
			WHERE table_schema = $1 AND table_name = 'workspace_exposures' AND column_name = 'fluid_tree'`, schema).Scan(&n); err != nil {
			t.Fatalf("look for the column: %v", err)
		}
		return n == 1
	}

	migrateTo(152)
	if hasColumn() {
		t.Fatal("at 152: workspace_exposures.fluid_tree exists already")
	}
	if _, err := admin.Exec(ctx, `INSERT INTO `+schema+`.workspace_exposures (id, tenant_id, user_id, workspace_id, port, created_at, last_used_at)
		VALUES ('ex_old', 'acme', 'alice', 'ws1', 8790, now(), now())`); err != nil {
		t.Fatalf("write a row before 0153: %v", err)
	}
	migrateTo(153)
	if !hasColumn() {
		t.Fatal("at 153: no workspace_exposures.fluid_tree column")
	}
	var tree *string
	if err := admin.QueryRow(ctx, `SELECT fluid_tree FROM `+schema+`.workspace_exposures WHERE id = 'ex_old'`).Scan(&tree); err != nil || tree != nil {
		t.Fatalf("a row from before 0153 has fluid_tree %v, %v; want NULL", tree, err)
	}
	up, err := os.ReadFile("migrations/0153_workspace_exposure_fluid.up.sql")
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
		t.Fatalf("apply 0153 a second time: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if !hasColumn() {
		t.Fatal("after a second up: no workspace_exposures.fluid_tree column")
	}
	migrateTo(152)
	if hasColumn() {
		t.Fatal("down to 152: workspace_exposures.fluid_tree is left")
	}
	migrateTo(153)
	if !hasColumn() {
		t.Fatal("up again: no workspace_exposures.fluid_tree column")
	}
}
