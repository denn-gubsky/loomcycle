package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestMigrate0201_AnAdminTokenFromBeforeTheMarkLeavesIt: the migration marks a
// deployment that holds an admin token row, a retired one included, and only
// then; it goes down and up again.
func TestMigrate0201_AnAdminTokenFromBeforeTheMarkLeavesIt(t *testing.T) {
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
	st, err := Open(ctx, Config{DSN: storeDSN, MaxOpenConns: 2, AutoMigrate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m, err := newMigrator(storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMigrator(m)
	for _, tc := range []struct {
		scope string
		want  bool
	}{{auth.ScopeRunsCreate, false}, {auth.ScopeAdmin, true}} {
		if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "def_old", Name: "old", TenantID: "acme", Subject: "old",
			TokenHash: "h", AllowedScopes: []string{tc.scope}, RetiredAt: time.Now().Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		for _, to := range []uint{200, 201} {
			if err := m.Migrate(to); err != nil {
				t.Fatalf("migrate to %d: %v", to, err)
			}
		}
		// Without the row, only the mark can answer.
		if _, err := st.pool.Exec(ctx, `DELETE FROM operator_token_defs`); err != nil {
			t.Fatal(err)
		}
		if got, err := st.OperatorTokenDefAdminEverStored(ctx); err != nil || got != tc.want {
			t.Errorf("a retired token with %s: ever stored = %v (%v), want %v", tc.scope, got, err, tc.want)
		}
	}
}

// TestOperatorTokenDefCreate_IsUndoneWhenTheAdminMarkCannotBeWritten: an admin
// token the store cannot remember does not come into being.
func TestOperatorTokenDefCreate_IsUndoneWhenTheAdminMarkCannotBeWritten(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s, ctx := fix.store.(*Store), context.Background()
	if _, err := s.pool.Exec(ctx, `ALTER TABLE admin_token_used ADD CONSTRAINT no_mark CHECK (false)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "def_t", Name: "t", TenantID: "acme", Subject: "t",
		TokenHash: "h", AllowedScopes: []string{auth.ScopeAdmin}}); err == nil {
		t.Error("the admin token was created without the mark")
	}
	if _, err := s.OperatorTokenDefGet(ctx, "def_t"); err == nil {
		t.Error("the refused token is stored")
	}
}
