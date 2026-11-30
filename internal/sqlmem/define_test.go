package sqlmem

import (
	"context"
	"testing"
)

// On postgres a SELECT … INTO creates a table, and sql_exec admits one led by
// WITH, so the leading keyword alone missed a statement that defines.
func TestManagerIsDefineStatement_PostgresSelectIntoDefines(t *testing.T) {
	pg := &Manager{managerCore: &managerCore{dialect: dialectPostgres}}
	lite := &Manager{managerCore: &managerCore{dialect: dialectSQLite}}
	for stmt, want := range map[string]bool{
		"WITH x AS (SELECT 1 AS a) SELECT * INTO t FROM x":             true,
		"with x as (select 1 as a) select a into unlogged t from x":    true,
		"WITH x AS (SELECT 1 AS a) INSERT INTO t SELECT a FROM x":      false,
		"MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE": false,
		"INSERT INTO t VALUES ('select 1 into x')":                     false,
		"INSERT INTO t VALUES ($$ into $$)":                            false,
		`UPDATE t SET "into" = 1`:                                      false,
		"CREATE TABLE t (x INT)":                                       true,
	} {
		if got := pg.IsDefineStatement(stmt); got != want {
			t.Errorf("postgres IsDefineStatement(%q) = %v, want %v", stmt, got, want)
		}
	}
	if lite.IsDefineStatement("WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x") {
		t.Error("sqlite: a WITH … INSERT INTO read as define")
	}
}

// The statement never reaches the engine today: the exec path refuses a write
// that could return rows (pgCheckExec), on its own and inside a batch, and the
// read path refuses SELECT … INTO. The define classification above is the
// second line, so a change to either check cannot reopen table creation to a
// caller without define.
func TestExec_PostgresWithSelectIntoIsRefusedOnEveryPath(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx := context.Background()
	key := userKey("t1", "select-into")
	stmt := "WITH x AS (SELECT 1 AS a) SELECT * INTO made FROM x"
	if _, err := m.Exec(ctx, key, stmt, nil, 0); err == nil {
		t.Fatal("Exec ran a WITH … SELECT INTO")
	}
	if _, err := m.QueryCapped(ctx, key, stmt, nil); err == nil {
		t.Fatal("QueryCapped ran a WITH … SELECT INTO")
	}
	if _, err := m.Batch(ctx, key, []BatchStatement{{Statement: stmt}}, false, 0); err == nil {
		t.Fatal("Batch ran a WITH … SELECT INTO")
	}
	if !m.IsDefineStatement(stmt) {
		t.Fatal("a statement that creates a table is not classified as define")
	}
}
