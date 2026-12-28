package sqlmem

import (
	"context"
	"testing"
)

// Postgres reads two string literals with a line break between them as ONE, with
// the escapes of the first. pgTokens reads each literal alone, so what follows
// could be code to one and text to the other, in both string readings at once.
// The hidden part here is set_config, which every agent statement is refused.
const (
	continuedRead = "SELECT 'y\\', E''\n'--\\'', set_config(chr(97)||chr(46)||chr(98), chr(99), false),\n'--'"
	continuedTwo  = "INSERT INTO t SELECT 'y\\' || E''\n'--\\''; DROP TABLE t; INSERT INTO u SELECT\n'--'"
)

func TestValidatePostgres_ACodeAfterAContinuedStringIsNotHidden(t *testing.T) {
	if pgCheckWrappable(continuedRead) == nil && validateStatementForDialect(continuedRead, true, dialectPostgres) == nil {
		t.Error("a denied call behind a continued string is taken for text")
	}
	if pgCheckWrappable(continuedTwo) == nil && validateStatementForDialect(continuedTwo, false, dialectPostgres) == nil {
		t.Error("a second statement behind a continued string is taken for text")
	}
	for _, stmt := range []string{
		"SELECT 'a'\n'b'", "SELECT 'a' -- c\n 'b'", "SELECT E'a'\r'b'", "SELECT $$a$$\n'b'",
	} {
		if pgCheckWrappable(stmt) == nil {
			t.Errorf("%q: a continued string is taken", stmt)
		}
	}
	for _, stmt := range []string{"SELECT 'it''s', 'b'", "SELECT 'a' ||\n'b'", "SELECT E'a\\'b', 'c'"} {
		if err := pgCheckWrappable(stmt); err != nil {
			t.Errorf("%q: refused: %v", stmt, err)
		}
	}
}

func TestQuery_PostgresRunsNoCallHiddenByAContinuedString(t *testing.T) {
	ctx := context.Background()
	m, _ := pgTestManager(t, Config{})
	key := agentKey("t1", "continued")
	mustExec(t, m, key, `CREATE TABLE t (x text)`, `CREATE TABLE u (x text)`)
	if res, err := m.QueryCapped(ctx, key, continuedRead, nil); err == nil {
		t.Errorf("the hidden set_config ran: %v", res.Rows)
	} else {
		t.Log("query:", err)
	}
	if _, err := m.Exec(ctx, key, continuedTwo, nil, 0); err == nil {
		t.Error("the hidden second statement ran")
	} else {
		t.Log("exec:", err)
	}
	if _, err := m.Query(ctx, key, `SELECT * FROM t`, nil); err != nil {
		t.Errorf("the hidden DROP TABLE ran: %v", err)
	}
}

// An agent's statement and a dump's go by the same rule for denied names.
func TestDeniedFunctions_NoSpellingPassesEitherCheck(t *testing.T) {
	for _, call := range []string{
		`pg_read_file('x')`,
		`PG_Read_File ('x')`,
		`pg_catalog.pg_read_file('x')`,
		`"pg_read_file"('x')`,
		`"pg_catalog" . "pg_read_file" ('x')`,
		"pg_read_file /* a (b */ -- c (\n ('x')",
		`U&"pg_r\0065ad_file"('x')`,
		`u&"pg_read_file"('x')`,
		`pg_catalog.U&"pg_r!0065ad_file" UESCAPE '!' ('x')`,
		`concat($$'$$, pg_read_file('x'))`,
		`concat($a$ ' -- $a$, pg_read_file('x'))`,
		`concat(E'\'', pg_read_file('x'), '')`,
		"concat(E'a'\n'b\\'', pg_read_file(chr(97)), '')",
	} {
		if err := checkPGDumpStmt(`CREATE TABLE "s"."b" (x text DEFAULT ` + call + `)`); err == nil {
			t.Errorf("dump: %s: taken", call)
		}
		stmt := `SELECT ` + call
		if pgCheckWrappable(stmt) == nil && validateStatementForDialect(stmt, true, dialectPostgres) == nil {
			t.Errorf("agent: %s: taken", call)
		}
	}
	// A name with a doubled quote in it is another name, and text is not a call.
	for _, ok := range []string{`"pg_read""_file"('x')`, `concat('pg_read_file(', $$pg_read_file('x')$$)`} {
		if err := checkPGDumpStmt(`CREATE TABLE "s"."b" (x text DEFAULT ` + ok + `)`); err != nil {
			t.Errorf("dump: %s: %v", ok, err)
		}
	}
}
