package postgres

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestMigrate0155_WorkspaceExposureFluidFeedsUpDownRoundTrips: migrating to
// 0155 adds workspace_exposures.fluid_feeds, feed_lease_holder and
// feed_lease_expires_at with NULL for a surface written before it (no feeds,
// no lease, RFC HR P2) and its tree and data untouched, plus the feed
// runner's partial index; the up file applied a second time is a no-op, down
// drops all of it, and up again adds it back.
func TestMigrate0155_WorkspaceExposureFluidFeedsUpDownRoundTrips(t *testing.T) {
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
	// columns reports how many of the three P2 columns exist, and whether
	// the feed index does.
	columns := func() (int, bool) {
		t.Helper()
		var n, idx int
		if err := admin.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = 'workspace_exposures'
			AND column_name IN ('fluid_feeds', 'feed_lease_holder', 'feed_lease_expires_at')`, schema).Scan(&n); err != nil {
			t.Fatalf("look for the columns: %v", err)
		}
		if err := admin.QueryRow(ctx, `SELECT COUNT(*) FROM pg_indexes
			WHERE schemaname = $1 AND indexname = 'workspace_exposures_fed'`, schema).Scan(&idx); err != nil {
			t.Fatalf("look for the index: %v", err)
		}
		return n, idx == 1
	}

	migrateTo(154)
	if n, idx := columns(); n != 0 || idx {
		t.Fatalf("at 154: %d feed columns, index %v; want none", n, idx)
	}
	const tree, data = `{"rev":1,"root":{"id":"a","type":"stat"}}`, `{"rev":1,"values":{"t":20}}`
	if _, err := admin.Exec(ctx, `INSERT INTO `+schema+`.workspace_exposures (id, tenant_id, user_id, workspace_id, port, created_at, last_used_at, fluid_tree, fluid_data)
		VALUES ('ex_old', 'acme', 'alice', 'ws1', 8790, now(), now(), $1, $2)`, tree, data); err != nil {
		t.Fatalf("write a row before 0155: %v", err)
	}
	migrateTo(155)
	if n, idx := columns(); n != 3 || !idx {
		t.Fatalf("at 155: %d feed columns, index %v; want 3 and the index", n, idx)
	}
	var feeds, holder, gotTree, gotData *string
	var expires any
	if err := admin.QueryRow(ctx, `SELECT fluid_feeds, feed_lease_holder, feed_lease_expires_at, fluid_tree, fluid_data
		FROM `+schema+`.workspace_exposures WHERE id = 'ex_old'`).Scan(&feeds, &holder, &expires, &gotTree, &gotData); err != nil {
		t.Fatal(err)
	}
	if feeds != nil || holder != nil || expires != nil {
		t.Fatalf("a row from before 0155 has feeds %v, holder %v, expiry %v; want NULL", feeds, holder, expires)
	}
	if gotTree == nil || *gotTree != tree || gotData == nil || *gotData != data {
		t.Fatalf("a row from before 0155 has tree %v, data %v; want both kept", gotTree, gotData)
	}
	up, err := os.ReadFile("migrations/0155_workspace_exposure_fluid_feeds.up.sql")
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
		t.Fatalf("apply 0155 a second time: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n, idx := columns(); n != 3 || !idx {
		t.Fatalf("after a second up: %d feed columns, index %v", n, idx)
	}
	migrateTo(154)
	if n, idx := columns(); n != 0 || idx {
		t.Fatalf("down to 154: %d feed columns, index %v left", n, idx)
	}
	migrateTo(155)
	if n, idx := columns(); n != 3 || !idx {
		t.Fatalf("up again: %d feed columns, index %v", n, idx)
	}
}
