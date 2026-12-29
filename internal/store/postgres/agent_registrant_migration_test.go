package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestMigrate0198_AnExistingRegistrationReadsAsUnrecorded: an agent
// registered before 0198 has nobody on record, so only an operator may remove
// it, and the migration goes down and up again.
func TestMigrate0198_AnExistingRegistrationReadsAsUnrecorded(t *testing.T) {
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
	if err := m.Migrate(196); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO `+schema+`.dynamic_agents(tenant_id, name, definition, created_at) VALUES ('acme', 'old', '{}', now())`); err != nil {
		t.Fatal(err)
	}
	for _, to := range []uint{198, 196, 198} {
		if err := m.Migrate(to); err != nil {
			t.Fatalf("migrate to %d: %v", to, err)
		}
	}
	st, err := Open(ctx, Config{DSN: storeDSN, MaxOpenConns: 2, AutoMigrate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r, err := st.DynamicAgentGet(ctx, "acme", "old")
	if err != nil || r.Creator.Recorded() || r.Creator.Subject != nil {
		t.Errorf("creator %+v (%v), want unrecorded", r.Creator, err)
	}
}
