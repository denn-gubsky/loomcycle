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
		"/* a comment */ CREATE TABLE t (a int);",
		"CREATE TABLE t (a int);  -- trailing\n",
		"CREATE TABLE t (a text default 'x;y')",
		"/**/ CREATE TABLE t (a int)",
		"/*/ */ CREATE TABLE t (a int)",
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

// SQLite ends a block comment at the first */ and Postgres nests them, so a
// nested opener can hide a statement from one reading: refused outright.
func TestDDL_NestedCommentOpenerIsRefused(t *testing.T) {
	for _, stmt := range []string{
		"/* /* */ CREATE TABLE x (a int) -- */ INSERT INTO t VALUES (1)",
		"INSERT INTO t VALUES (1) /* a /* b */ c */",
		// The inner opener shares its / with the closer.
		"/* /*/ INSERT INTO t VALUES (1) */ */ DROP TABLE x",
	} {
		if k, err := ClassifySQL(stmt); err == nil || err.Code != RefuseSQLUnclassifiable {
			t.Errorf("%q: %v, %v; want %s", stmt, k, err, RefuseSQLUnclassifiable)
		}
	}
}

// A WITH can lead to a SELECT INTO, which makes a table in Postgres: a
// statement starting with WITH is refused, not read as a write.
func TestDDL_WithLeadingStatementIsRefused(t *testing.T) {
	for _, stmt := range []string{
		"WITH x AS (SELECT 1 AS a) SELECT * INTO newtable FROM x",
		"WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x",
		"SELECT 1 INTO newtable",
	} {
		if k, err := ClassifySQL(stmt); err == nil || err.Code != RefuseSQLUnclassifiable {
			t.Errorf("%q: %v, %v; want %s", stmt, k, err, RefuseSQLUnclassifiable)
		}
	}
}

// Postgres ends a -- comment at \r as well as \n; SQLite only at \n. A
// statement behind a bare \r is a different statement to each: refused.
func TestDDL_CarriageReturnInLineCommentIsRefused(t *testing.T) {
	for _, stmt := range []string{
		"--\rCREATE RULE r AS ON INSERT TO t DO INSTEAD\nDELETE FROM u",
		"-- note\rDROP TABLE x\nINSERT INTO t VALUES (1)",
	} {
		if k, err := ClassifySQL(stmt); err == nil || err.Code != RefuseSQLUnclassifiable {
			t.Errorf("%q: %v, %v; want %s", stmt, k, err, RefuseSQLUnclassifiable)
		}
	}
	if k, err := ClassifySQL("-- note\r\nINSERT INTO t VALUES (1)"); err != nil || k != SQLWrite {
		t.Errorf("a CRLF line ending: %v, %v; want a write", k, err)
	}
}
