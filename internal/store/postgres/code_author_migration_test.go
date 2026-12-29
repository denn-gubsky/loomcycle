package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestMigrate0197_CodeStoredBeforeTheAuthorWasKeptReadsAsUnknown: a definition
// of an earlier release says nothing about who wrote its code, and must not
// read as the operator's; the migration goes down and up again.
func TestMigrate0197_CodeStoredBeforeTheAuthorWasKeptReadsAsUnknown(t *testing.T) {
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
	if _, err := st.AgentDefCreate(ctx, store.AgentDefRow{DefID: "def_old", Name: "old", TenantID: "acme",
		Definition: []byte(`{"provider":"code-js","code_body":"function run(){}"}`), ContentSHA256: "x", CodeAuthorClass: store.CodeAuthorAdmin, OperatorAuthored: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.AgentDefSetActive(ctx, "acme", "old", "def_old", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	m, err := newMigrator(storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMigrator(m)
	for _, to := range []uint{194, 197} {
		if err := m.Migrate(to); err != nil {
			t.Fatalf("migrate to %d: %v", to, err)
		}
	}
	got, err := st.AgentDefGet(ctx, "def_old")
	if err != nil || got.CodeAuthorClass != "" {
		t.Errorf("author %q (%v), want none recorded", got.CodeAuthorClass, err)
	}
	var seen []store.ActiveCodeDef
	if err := st.EachActiveCodeDef(ctx, func(d store.ActiveCodeDef) error { seen = append(seen, d); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].Name != "old" || seen[0].Author != "" {
		t.Errorf("active code definitions = %+v, want the old one with no author, though an operator is marked on it", seen)
	}
}
