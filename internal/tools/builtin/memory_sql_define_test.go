package builtin

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HN §3.3 on the postgres tier: a caller without define on a scope may
// not create a table through a WITH-led SELECT … INTO either, while a WITH-led
// INSERT INTO stays a write it may run.
func TestMemorySQL_DefineDeniedCoversPostgresSelectInto(t *testing.T) {
	dsn := os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN")
	if dsn == "" {
		t.Skip("set LOOMCYCLE_TEST_SQLMEM_PG_DSN to run the postgres define test")
	}
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	dropAllSqlmemScopes(t, raw)
	mgr, err := sqlmem.NewPostgres(context.Background(), sqlmem.Config{PgDSN: dsn, StatementTimeoutMS: 30000, MaxRows: 1000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close(); dropAllSqlmemScopes(t, raw); _ = raw.Close() })
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := &Memory{Store: st, SqlMem: mgr}

	base := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{UserID: "mia", TenantID: "acme"})
	operator := tools.WithRunPolicy(base, tools.RunPolicy{SqlMem: tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}}})
	member := tools.WithRunPolicy(base, tools.RunPolicy{SqlMem: tools.SqlMemPolicyValue{
		AllowedScopes: []string{"tenant"}, DefineDeniedScopes: []string{"tenant"}}})

	if _, f := m.SQLExec(operator, "tenant", "CREATE TABLE reg (a INT)", nil); f != nil {
		t.Fatalf("operator CREATE: %v", f)
	}
	if _, f := m.SQLExec(member, "tenant", "WITH x AS (SELECT 1 AS a) SELECT * INTO made FROM x", nil); f == nil || f.Code != SQLCodeDefineDenied {
		t.Fatalf("member WITH … SELECT INTO = %+v, want define_denied", f)
	}
	if _, f := m.SQLBatch(member, "tenant", []SQLStatement{{Statement: "WITH x AS (SELECT 1 AS a) SELECT * INTO made FROM x"}}, false); f == nil || f.Code != SQLCodeDefineDenied || f.StatementIndex != 0 {
		t.Fatalf("member batch WITH … SELECT INTO = %+v, want define_denied at 0", f)
	}
	if res, f := m.SQLExec(member, "tenant", "WITH x AS (SELECT 1 AS a) INSERT INTO reg SELECT a FROM x", nil); f != nil || res.RowsAffected != 1 {
		t.Fatalf("member WITH … INSERT INTO = %+v %v, want one row written", res, f)
	}
}
