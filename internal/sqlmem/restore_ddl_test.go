package sqlmem

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// A snapshot's schema statements run on the runtime's own connection, so a dump
// carrying anything but single CREATE statements is refused before any of it runs.
func TestRestoreScope_RefusesADumpStatementThatIsNotACreate(t *testing.T) {
	ctx := context.Background()
	for name, stmt := range map[string]string{
		"vacuum into":      `VACUUM INTO '%s'`,
		"attach":           `ATTACH DATABASE '%s' AS other`,
		"pragma":           `PRAGMA user_version = 7`,
		"second in line":   `CREATE TABLE b (x TEXT); ATTACH DATABASE '%s' AS other`,
		"behind comment":   `/* CREATE */ VACUUM INTO '%s'`,
		"trigger body":     `CREATE TRIGGER tr AFTER INSERT ON a BEGIN DELETE FROM a; END`,
		"data, not schema": `INSERT INTO a VALUES ('planted')`,
		"drop":             `DROP TABLE a`,
		"as select":        `CREATE TABLE b AS SELECT 'planted' AS x`,
		"temp table":       `CREATE TEMP TABLE b (x TEXT)`,
		"temp trigger":     `CREATE TEMP TRIGGER tr AFTER INSERT ON a BEGIN SELECT 1; END`,
	} {
		for _, post := range []bool{false, true} {
			m := newTestManager(t, Config{})
			key := agentKey("t1", "ddl")
			outside := filepath.Join(t.TempDir(), "outside.db")
			dump := &ScopeDump{DDL: []string{`CREATE TABLE a (x TEXT)`}}
			bad := strings.Replace(stmt, "%s", outside, 1)
			if post {
				dump.PostDDL = []string{bad}
			} else {
				dump.DDL = append(dump.DDL, bad)
			}
			if err := m.RestoreScope(ctx, key, dump); err == nil {
				t.Errorf("%s (post=%v): the restore took it", name, post)
			}
			if _, err := os.Stat(outside); !os.IsNotExist(err) {
				t.Errorf("%s (post=%v): a file outside the scope was created", name, post)
			}
			if keys, err := m.ListScopes(ctx); err != nil || len(keys) != 0 {
				t.Errorf("%s (post=%v): the refused dump left scopes %v, %v", name, post, keys, err)
			}
		}
	}
}

// What sqlite_master holds passes the form check, however the agent wrote it.
func TestRestoreScope_SQLiteTakesEveryFormAnExportWrites(t *testing.T) {
	ctx, m, key := context.Background(), newTestManager(t, Config{}), agentKey("t1", "forms")
	mustExec(t, m, key,
		`CREATE TABLE IF NOT EXISTS plain (x TEXT)`,
		`CREATE TABLE "od;d (" (x TEXT DEFAULT 'a;b', y INT CHECK (y > 0))`,
		`CREATE TABLE [br ackets] (x TEXT PRIMARY KEY) WITHOUT ROWID`,
		`CREATE TABLE 'quoted' (x TEXT)`,
		`CREATE TABLE copied AS SELECT 1 AS n`,
		`CREATE /* a */ TABLE -- b
		 commented (x TEXT)`,
		`CREATE VIRTUAL TABLE words USING fts5(body)`,
		`CREATE UNIQUE INDEX plain_x ON plain (x)`,
		`CREATE INDEX odd_x ON "od;d (" (x) WHERE x <> ';'`,
		`CREATE VIEW v AS SELECT x FROM plain`)
	dump := mustExport(t, m, key)
	if len(dump.DDL) != 10 {
		t.Fatalf("the dump has %d statements, want 10: %q", len(dump.DDL), dump.DDL)
	}
	if err := m.RestoreScope(ctx, agentKey("t1", "copy"), dump); err != nil {
		t.Fatal(err)
	}
}

func TestCheckPGDumpStmt(t *testing.T) {
	for _, ok := range []string{
		`CREATE TYPE "s"."mood" AS ENUM ('a;b', 'it''s', 'back\')`,
		`CREATE SEQUENCE IF NOT EXISTS "s"."t_id_seq"`,
		"CREATE TABLE \"s\".\"t;\" (\n  \"id\" bigint DEFAULT nextval('t_id_seq'::regclass) NOT NULL,\n  \"x\" text DEFAULT E'\\\\;'::text\n)",
		"CREATE TABLE \"s\".\"none\" (\n  \n)",
		`CREATE UNIQUE INDEX i ON s.t USING btree (lower(x)) WHERE x <> ';'::text`,
		`CREATE INDEX i ON s.t USING gin (to_tsvector('english'::regconfig, x))`,
		`ALTER TABLE "s"."t" ADD CONSTRAINT "c" CHECK (x = ANY (ARRAY['a'::text, 'b'::text]))`,
		`ALTER TABLE "s"."t" ADD CONSTRAINT "f" FOREIGN KEY (a, b) REFERENCES s.u(a, b) ON DELETE SET NULL (a, b) DEFERRABLE`,
	} {
		if err := checkPGDumpStmt(ok); err != nil {
			t.Errorf("%s: refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		`CREATE TABLE b (); DROP TABLE a`,
		`CREATE TABLE b (); GRANT ALL ON a TO PUBLIC`,
		`CREATE INDEX i ON a (x); DROP TABLE a`,
		`CREATE TABLE b (x text DEFAULT 'a\'); DROP TABLE a; --')`,
		`SELECT pg_sleep(0)`,
		`SELECT pg_catalog.setval('a; DROP TABLE a; --', 1, true)`,
		`CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		`CREATE OR REPLACE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		`CREATE TABLE b AS SELECT 1`,
		`CREATE TABLE b (x) AS SELECT 1`,
		`CREATE VIEW b AS SELECT 1`,
		`CREATE TRIGGER g AFTER INSERT ON a EXECUTE FUNCTION f()`,
		`CREATE SCHEMA other CREATE TABLE b (x int)`,
		`ALTER TABLE a DROP COLUMN x`,
		`ALTER TABLE a ADD CONSTRAINT c CHECK (true), DROP COLUMN x`,
		`ALTER TABLE a OWNER TO other`,
		`CREATE TABLE b (x text DEFAULT set_config('a.b', 'c', false))`,
		`COMMIT`,
		`CREATE INDEX i ON a (x)`,
		`ALTER TABLE a ADD CONSTRAINT c`,
		"ALTER TABLE a ADD CONSTRAINT c CHECK (x <> E'a'\n'b\\''), DROP COLUMN x, ADD CONSTRAINT d CHECK (x <> '')",
		`CREATE TABLE b (x int`,
	} {
		if err := checkPGDumpStmt(bad); err == nil {
			t.Errorf("%s: taken", bad)
		}
	}
	if pgSetvalRe.MatchString(`SELECT pg_catalog.setval('a; DROP TABLE a; --', 1, true)`) {
		t.Error("a sequence name that is not two quoted names is taken for an export's setval")
	}
	if !pgSetvalRe.MatchString(`SELECT pg_catalog.setval('"s"."it''s ""q"" seq"', -5, false)`) {
		t.Error("an export's own setval is not recognised")
	}
}

// Nothing of an edited dump runs, on a scope that holds a table worth dropping.
func TestRestoreScope_PostgresRunsNothingOfAnEditedDump(t *testing.T) {
	ctx := context.Background()
	m, _ := pgTestManager(t, Config{})
	key := agentKey("t1", "edited")
	mustExec(t, m, key, `CREATE TABLE a (id bigserial, x text)`, `INSERT INTO a (x) VALUES ('1')`)
	for name, edit := range map[string]func(*ScopeDump){
		"second statement": func(d *ScopeDump) { d.DDL = append(d.DDL, `CREATE TABLE b (); DROP TABLE a`) },
		"in a foreign key": func(d *ScopeDump) { d.PostDDL = append(d.PostDDL, `CREATE TABLE b (); DROP TABLE a`) },
		"select":           func(d *ScopeDump) { d.DDL = append(d.DDL, `SELECT pg_sleep(0)`) },
		"function": func(d *ScopeDump) {
			d.DDL = append(d.DDL, `CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'`)
		},
		"as select":         func(d *ScopeDump) { d.DDL = append(d.DDL, `CREATE TABLE b AS SELECT 1 AS x`) },
		"sequence name":     func(d *ScopeDump) { d.DDL = append(d.DDL, `SELECT pg_catalog.setval('a; DROP TABLE a; --', 1, true)`) },
		"column type":       func(d *ScopeDump) { d.Tables[0].ColumnTypes[0] = `text), (SELECT 1` },
		"column type, call": func(d *ScopeDump) { d.Tables[0].ColumnTypes[1] = `text || pg_sleep(0)` },
	} {
		dump := mustExport(t, m, key)
		edit(dump)
		for _, dst := range []ScopeKey{key, agentKey("t1", "fresh")} {
			if name == "column type" || name == "column type, call" {
				if dst == key {
					// The comparison prints rows through the types only when one is not
					// found as dumped.
					dump.Tables[0].Rows[0][1] = "2"
				}
			}
			var skipped *RestoreSkippedError
			if err := m.RestoreScope(ctx, dst, dump); err == nil || errors.As(err, &skipped) {
				t.Errorf("%s, into %s: %v, want a refusal", name, dst.ScopeID, err)
			}
			if _, err := m.Query(ctx, dst, `SELECT 1 FROM b`, nil); err == nil {
				t.Errorf("%s, into %s: a table of the dump was made", name, dst.ScopeID)
			}
		}
		if got := column(t, m, key, `SELECT x FROM a`); len(got) != 1 {
			t.Fatalf("%s: the live table holds %v", name, got)
		}
	}
}

func TestRestoreFailure_NamesNoValue(t *testing.T) {
	err := fmt.Errorf("x: %w", &restoreRowError{"people", &pgconn.PgError{Code: "22P02", Message: `invalid input syntax: "private"`}})
	if code, table := RestoreFailure(err); code != "22P02" || table != "people" {
		t.Errorf("RestoreFailure = %q, %q", code, table)
	}
	m := newTestManager(t, Config{})
	dup := &ScopeDump{DDL: []string{`CREATE TABLE p (x TEXT PRIMARY KEY)`}, Tables: []TableDump{{Name: "p", Columns: []string{"x"}, Rows: [][]any{{"a"}, {"a"}}}}}
	if code, table := RestoreFailure(m.RestoreScope(context.Background(), agentKey("t1", "dup"), dup)); code != "sqlite 1555" || table != "p" {
		t.Errorf("RestoreFailure = %q, %q", code, table)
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
