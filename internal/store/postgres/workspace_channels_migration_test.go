package postgres

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestMigrate0151_WorkspaceChannelsUpDownRoundTrips: migrating to 0151 adds
// the workspaces.channels column with NULL for a row written before it (none
// declared, RFC HL P2), the up file applied a second time is a no-op, down
// drops it, and up again adds it back.
func TestMigrate0151_WorkspaceChannelsUpDownRoundTrips(t *testing.T) {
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
			WHERE table_schema = $1 AND table_name = 'workspaces' AND column_name = 'channels'`, schema).Scan(&n); err != nil {
			t.Fatalf("look for the column: %v", err)
		}
		return n == 1
	}

	migrateTo(149)
	if hasColumn() {
		t.Fatal("at 149: workspaces.channels exists already")
	}
	if _, err := admin.Exec(ctx, `INSERT INTO `+schema+`.workspaces (id, tenant_id, user_id, name, worker_id, owner_run_id, state, created_at, updated_at)
		VALUES ('ws_old', 'acme', 'alice', 'work', 'w1', 'run-1', 'ready', now(), now())`); err != nil {
		t.Fatalf("write a row before 0151: %v", err)
	}
	migrateTo(151)
	if !hasColumn() {
		t.Fatal("at 151: no workspaces.channels column")
	}
	var chans *string
	if err := admin.QueryRow(ctx, `SELECT channels FROM `+schema+`.workspaces WHERE id = 'ws_old'`).Scan(&chans); err != nil || chans != nil {
		t.Fatalf("a row from before 0151 has channels %v, %v; want NULL", chans, err)
	}
	up, err := os.ReadFile("migrations/0151_workspace_channels.up.sql")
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
		t.Fatalf("apply 0151 a second time: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if !hasColumn() {
		t.Fatal("after a second up: no workspaces.channels column")
	}
	migrateTo(149)
	if hasColumn() {
		t.Fatal("down to 149: workspaces.channels is left")
	}
	migrateTo(151)
	if !hasColumn() {
		t.Fatal("up again: no workspaces.channels column")
	}
}
