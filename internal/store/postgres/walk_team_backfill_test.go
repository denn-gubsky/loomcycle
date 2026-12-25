package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestMigrate0188_MarksWalksWrittenBeforeTheColumn: a walk's own run written at
// schema version 187 is known only by its agent id. After migrating up it is in
// the listing of walks, and an ordinary agent's run is not.
func TestMigrate0188_MarksWalksWrittenBeforeTheColumn(t *testing.T) {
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
	if err := m.Migrate(187); err != nil {
		closeMigrator(m)
		t.Fatalf("migrate to 187: %v", err)
	}
	closeMigrator(m)

	seed, err := pgxpool.New(ctx, storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO sessions(id, tenant_id, agent, created_at) VALUES ('s_1', 't', 'team:w', now())`,
		`INSERT INTO runs(id, session_id, status, started_at, tenant_id, agent_id) VALUES ('r_walk', 's_1', 'completed', now(), 't', 'team:w')`,
		`INSERT INTO runs(id, session_id, status, started_at, tenant_id, agent_id) VALUES ('r_agent', 's_1', 'completed', now(), 't', 'teamwork')`,
	} {
		if _, err := seed.Exec(ctx, q); err != nil {
			seed.Close()
			t.Fatalf("%s: %v", q, err)
		}
	}
	seed.Close()

	st, err := Open(ctx, Config{DSN: storeDSN, MaxOpenConns: 4, AutoMigrate: true})
	if err != nil {
		t.Fatalf("Open (migrating up from 187): %v", err)
	}
	defer st.Close()
	got, _, err := st.ListWalks(ctx, store.WalkFilter{TenantID: "t", Team: "w"}, 10, "")
	if err != nil || len(got) != 1 || got[0].ID != "r_walk" {
		t.Errorf("listed %d walks (%v), want r_walk alone", len(got), err)
	}
	down, err := newMigrator(storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMigrator(down)
	if err := down.Migrate(187); err != nil {
		t.Fatalf("migrate down to 187: %v", err)
	}
	if err := down.Up(); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
}
