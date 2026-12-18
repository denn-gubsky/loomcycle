package appgrant

import "testing"

// A1 §1: the statement's first keyword, past comments, whitespace and case,
// says whether sql_exec needs define.
func TestDDL_CreateAlterDropNeedDefine(t *testing.T) {
	for _, stmt := range []string{
		"CREATE TABLE t (a int)",
		"create index i on t(a)",
		"  \n\tAlter table t add column b int",
		"DROP TABLE t",
		"truncate t",
		"COMMENT ON TABLE t IS 'x'",
		"GRANT SELECT ON t TO r",
		"REVOKE SELECT ON t FROM r",
		"-- make it\nCREATE TABLE t (a int)",
		"/* a /* nested */ comment */ CREATE TABLE t (a int);",
		"CREATE TABLE t (a int);  -- trailing\n",
		"CREATE TABLE t (a text default 'x;y')",
	} {
		if k, err := ClassifySQL(stmt); err != nil || k != SQLDefine {
			t.Errorf("%q: %v, %v; want define", stmt, k, err)
		}
	}
	for _, stmt := range []string{
		"INSERT INTO t VALUES (1)",
		"update t set a = 2",
		"DELETE FROM t WHERE a = ';'",
		"replace into t values (1)",
		"WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x",
		"INSERT INTO t VALUES ('it''s; fine')",
		`INSERT INTO "odd;name" VALUES (1)`,
	} {
		if k, err := ClassifySQL(stmt); err != nil || k != SQLWrite {
			t.Errorf("%q: %v, %v; want write", stmt, k, err)
		}
	}
}

// What the classifier cannot place is refused, never guessed: a second
// statement (however it is hidden from one backend's reading), a statement
// that is neither a write nor DDL, an unfinished quote or comment, nothing.
func TestDDL_UnclassifiableStatementIsRefused(t *testing.T) {
	for _, stmt := range []string{
		"INSERT INTO t VALUES (1); DROP TABLE t",
		"INSERT INTO t VALUES (1);DROP TABLE t",
		"INSERT INTO t VALUES (1); -- c\n DROP TABLE t",
		// Postgres reads E'\'' as one quote; SQLite reads the string as
		// ending at the backslash, leaving the DROP outside it.
		`INSERT INTO t VALUES (E'\'); DROP TABLE t; --')`,
		// SQLite reads [..] as an identifier; Postgres does not.
		"INSERT INTO t VALUES (1) [; DROP TABLE t; ]",
		// Postgres reads $x$..$x$ as a string; SQLite does not.
		"INSERT INTO t VALUES ($x$; DROP TABLE t; $x$)",
		"SELECT 1",
		"PRAGMA writable_schema = 1",
		"ATTACH DATABASE '/etc/x' AS x",
		"VACUUM",
		"(DELETE FROM t)",
		"INSERT INTO t VALUES ('unterminated",
		"INSERT INTO t /* unterminated",
		"",
		"   -- only a comment",
		";",
	} {
		if k, err := ClassifySQL(stmt); err == nil || err.Code != RefuseSQLUnclassifiable {
			t.Errorf("%q: %v, %v; want %s", stmt, k, err, RefuseSQLUnclassifiable)
		}
	}
}
