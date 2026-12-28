package sqlmem

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// A restore that cannot finish changes nothing: neither the plane loaded first,
// nor the schema. And what a dump does not carry, it says.

// splitScope makes a scope with one table on each plane and returns its dump.
func splitScope(t *testing.T, m *Manager, key ScopeKey) *ScopeDump {
	t.Helper()
	mustExec(t, m, key, `CREATE TABLE notes (body TEXT)`, `INSERT INTO notes VALUES ('n')`)
	mustExec(t, m.DocPlane(), key, `CREATE TABLE chunks (id TEXT PRIMARY KEY, extra TEXT)`, `INSERT INTO chunks VALUES ('c1', 'x'), ('c2', 'y')`)
	if err := m.DocPlane().AdoptAgentTables(context.Background(), key, []string{"chunks"}); err != nil {
		t.Fatal(err)
	}
	return mustExport(t, m, key)
}

func TestRestoreScope_AnEmptyTableThatLacksAColumnStopsBothPlanes(t *testing.T) {
	restoreRuleManagers(t, func(t *testing.T, m *Manager) {
		key, doc := agentKey("t1", "writer"), m.DocPlane()
		dump := splitScope(t, m, key)
		mustExec(t, m, key, `DELETE FROM notes`)
		mustExec(t, doc, key, `DROP TABLE chunks`, `CREATE TABLE chunks (id TEXT PRIMARY KEY)`)
		wantSkipped(t, m.RestoreScope(context.Background(), key, dump), SkippedTable{"chunks", "columns_differ"})
		if got := column(t, m, key, `SELECT body FROM notes`); len(got) != 0 {
			t.Errorf("notes = %v, want nothing written", got)
		}
	})
}

// No check before the load can see this failure: two dumped rows with one key.
func TestRestoreScope_ADocumentPlaneThatFailsUndoesTheAgentPlane(t *testing.T) {
	restoreRuleManagers(t, func(t *testing.T, m *Manager) {
		ctx, key := context.Background(), agentKey("t1", "writer")
		dump := splitScope(t, m, key)
		dst := agentKey("t1", "other")
		mustExec(t, m, dst, `CREATE TABLE mine (id TEXT)`)
		chunks := &dump.Tables[len(dump.Tables)-1]
		id := chunks.Rows[1][0]
		chunks.Rows[1][0] = chunks.Rows[0][0]
		err := m.RestoreScope(ctx, dst, dump)
		var skipped *RestoreSkippedError
		if err == nil || errors.As(err, &skipped) || strings.Contains(err.Error(), "partly") {
			t.Fatalf("restore = %v, want a plain failure", err)
		}
		if _, err := m.Query(ctx, dst, `SELECT * FROM notes`, nil); err == nil {
			t.Error("the agent plane was written before its document plane failed")
		}
		chunks.Rows[1][0] = id
		if err := m.RestoreScope(ctx, dst, dump); err != nil {
			t.Fatalf("the next restore: %v", err)
		}
		if n, c := column(t, m, dst, `SELECT body FROM notes`), column(t, m.DocPlane(), dst, `SELECT id FROM chunks`); len(n) != 1 || len(c) != 2 {
			t.Errorf("after the next restore: notes %v, chunks %v", n, c)
		}
	})
}

// Two restores of one snapshot at the same time, as a caller that gave up on the
// first and tried again makes, write each row once.
func TestRestoreScope_TwoAtOnceWriteEachRowOnce(t *testing.T) {
	restoreRuleManagers(t, func(t *testing.T, m *Manager) {
		ctx, src, dst := context.Background(), agentKey("t1", "src"), agentKey("t1", "dst")
		mustExec(t, m, src, `CREATE TABLE a (v TEXT)`, `INSERT INTO a VALUES ('1'), ('2'), ('2')`)
		dump := mustExport(t, m, src)
		mustExec(t, m, dst, `CREATE TABLE a (v TEXT)`)
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = m.RestoreScope(ctx, dst, dump) }()
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Error(err)
			}
		}
		if got := column(t, m, dst, `SELECT v FROM a ORDER BY v`); !reflect.DeepEqual(got, []string{"1", "2", "2"}) {
			t.Errorf("rows = %v", got)
		}
	})
}

// throughJSON is the dump as a snapshot file hands it back.
func throughJSON(t *testing.T, dump *ScopeDump) *ScopeDump {
	t.Helper()
	b, err := json.Marshal(dump)
	if err != nil {
		t.Fatal(err)
	}
	out := &ScopeDump{}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRestoreScope_SQLiteGeneratedColumns(t *testing.T) {
	ctx, key := context.Background(), agentKey("t1", "writer")
	src := newTestManager(t, Config{})
	mustExec(t, src, key, `CREATE TABLE g (a INTEGER, b INTEGER GENERATED ALWAYS AS (a * 2) STORED, c INTEGER AS (a * 3))`,
		`INSERT INTO g (a) VALUES (1), (2)`, `CREATE TABLE other (v TEXT)`, `INSERT INTO other VALUES ('x')`)
	dump := throughJSON(t, mustExport(t, src, key))

	// As an export from before generated columns were left out wrote it.
	old := throughJSON(t, dump)
	old.Tables[0] = TableDump{Name: "g", Columns: []string{"a", "b", "c"}, Rows: [][]any{
		{map[string]any{"$int": "1"}, map[string]any{"$int": "2"}, map[string]any{"$int": "3"}},
		{map[string]any{"$int": "2"}, map[string]any{"$int": "4"}, map[string]any{"$int": "6"}}}}
	for name, d := range map[string]*ScopeDump{"new": dump, "old": old} {
		if err := src.RestoreScope(ctx, key, d); err != nil {
			t.Errorf("%s dump over its source: %v", name, err)
		}
		dst := newTestManager(t, Config{})
		if err := dst.RestoreScope(ctx, key, d); err != nil {
			t.Errorf("%s dump into an empty scope: %v", name, err)
			continue
		}
		if got := column(t, dst, key, `SELECT a || ',' || b || ',' || c FROM g ORDER BY a`); !reflect.DeepEqual(got, []string{"1,2,3", "2,4,6"}) {
			t.Errorf("%s dump: g = %v", name, got)
		}
	}
}

// JSON has neither bytes nor infinity.
func TestRestoreScope_SQLiteValuesJSONCannotHold(t *testing.T) {
	ctx, key := context.Background(), agentKey("t1", "writer")
	src, dst := newTestManager(t, Config{}), newTestManager(t, Config{})
	mustExec(t, src, key, `CREATE TABLE v (a TEXT, b REAL)`, `INSERT INTO v VALUES (CAST(x'61ff' AS TEXT), 9e999), (NULL, -9e999)`)
	dump := throughJSON(t, mustExport(t, src, key))
	if err := dst.RestoreScope(ctx, key, dump); err != nil {
		t.Fatal(err)
	}
	const read = `SELECT typeof(a) || hex(a) || typeof(b) || (b > 0) FROM v ORDER BY b DESC`
	if got, want := column(t, dst, key, read), column(t, src, key, read); !reflect.DeepEqual(got, want) {
		t.Errorf("restored %v, want %v", got, want)
	}
	mustExec(t, src, key, `UPDATE v SET a = CAST(x'61fe' AS TEXT) WHERE a IS NOT NULL`)
	wantSkipped(t, src.RestoreScope(ctx, key, dump), SkippedTable{"v", SkipHasRows})
}

func TestExportScope_SQLiteNamesAContentlessIndex(t *testing.T) {
	m, key := newTestManager(t, Config{}), agentKey("t1", "writer")
	mustExec(t, m, key, `CREATE VIRTUAL TABLE kept USING fts5(body)`)
	if d := mustExport(t, m, key); len(d.LeftOut) != 0 {
		t.Errorf("left out = %v, want nothing", d.LeftOut)
	}
	mustExec(t, m, key, `CREATE VIRTUAL TABLE idx USING fts5(body, content='')`)
	if d := mustExport(t, m, key); len(d.LeftOut) != 1 || !strings.Contains(d.LeftOut[0], `"idx"`) {
		t.Errorf("left out = %v, want the contentless table", d.LeftOut)
	}
}

// The deadline ends a comparison that is running, not only one not begun.
func TestRestoreScope_SQLiteDeadlineInterruptsARunningComparison(t *testing.T) {
	m, key := newTestManager(t, Config{}), agentKey("t1", "writer")
	mustExec(t, m, key, `CREATE TABLE docs (id TEXT)`, `INSERT INTO docs VALUES ('gone')`)
	dump := mustExport(t, m, key)
	mustExec(t, m, key, `DELETE FROM docs`,
		`INSERT INTO docs WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 600000) SELECT 'row ' || i FROM n`)
	err := m.restoreWithin(context.Background(), key, dump, 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "was stopped after") || !strings.Contains(err.Error(), "compare table") {
		t.Fatalf("restore = %v, want it stopped in the comparison", err)
	}
	wantSkipped(t, m.RestoreScope(context.Background(), key, dump), SkippedTable{"docs", SkipHasRows})
}

// ---- postgres only (CI's SQL Memory Postgres job)

func TestExportScope_PostgresNamesWhatItLeavesOut(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	key := agentKey("t1", "writer")
	mustExec(t, m, key, `CREATE TABLE plain (id INT)`)
	if d := mustExport(t, m, key); len(d.LeftOut) != 0 {
		t.Errorf("left out of a plain table = %v", d.LeftOut)
	}
	mustExec(t, m, key,
		`CREATE VIEW v AS SELECT id FROM plain`,
		`CREATE MATERIALIZED VIEW mv AS SELECT id FROM plain`,
		`CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'`,
		`CREATE TRIGGER tr BEFORE INSERT ON plain FOR EACH ROW EXECUTE FUNCTION f()`,
		`CREATE POLICY p ON plain USING (true)`,
		`CREATE DOMAIN d AS INT`,
		`CREATE TABLE ident (id INT GENERATED ALWAYS AS IDENTITY)`)
	got := strings.Join(mustExport(t, m, key).LeftOut, "; ")
	for _, want := range []string{"1 view(s)", "1 materialized view(s)", "1 trigger(s)", "1 function(s)", "1 row security policy", "1 user-defined type(s)", "1 identity setting(s)"} {
		if !strings.Contains(got, want) {
			t.Errorf("left out = %q, want %q in it", got, want)
		}
	}
}

func TestDump_PostgresPartitionsAndInheritedRowsOnce(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx, src, dst := context.Background(), agentKey("t1", "src"), agentKey("t1", "dst")
	mustExec(t, m, src,
		`CREATE TABLE ev (id INT PRIMARY KEY, v TEXT) PARTITION BY RANGE (id)`,
		`CREATE TABLE ev_1 PARTITION OF ev FOR VALUES FROM (0) TO (10)`,
		`CREATE TABLE ev_2 PARTITION OF ev FOR VALUES FROM (10) TO (20)`,
		`INSERT INTO ev VALUES (1, 'a'), (11, 'b')`,
		`CREATE TABLE refs (ev INT REFERENCES ev (id))`, `INSERT INTO refs VALUES (11)`,
		`CREATE TABLE base (id INT)`, `CREATE TABLE child (more TEXT) INHERITS (base)`,
		`INSERT INTO base VALUES (1)`, `INSERT INTO child VALUES (2, 'x')`)
	dump := throughJSON(t, mustExport(t, m, src))
	if got := strings.Join(dump.LeftOut, "; "); !strings.Contains(got, "1 partitioned table(s)") || !strings.Contains(got, "1 inheritance link(s)") {
		t.Errorf("left out = %q, want the partitioning and the inheritance", got)
	}
	if err := m.RestoreScope(ctx, src, dump); err != nil {
		t.Errorf("over its source: %v", err)
	}
	if err := m.RestoreScope(ctx, dst, dump); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string][]string{
		`SELECT id FROM ev ORDER BY id`: {"1", "11"},
		`SELECT id FROM base`:           {"1"},
		`SELECT id FROM child`:          {"2"},
		`SELECT ev FROM refs`:           {"11"},
	} {
		if got := column(t, m, dst, query); !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %v, want %v", query, got, want)
		}
	}
	if _, err := m.Query(ctx, dst, `SELECT * FROM ev_1`, nil); err == nil {
		t.Error("a partition came back as a table of its own")
	}
}

// A foreign key is checked after the rows are in: one that fails takes them, and
// the schema, back out.
func TestRestoreScope_PostgresAFailedForeignKeyLeavesNothing(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx, src, dst := context.Background(), agentKey("t1", "src"), agentKey("t1", "dst")
	mustExec(t, m, src, `CREATE TABLE a (id INT PRIMARY KEY)`, `CREATE TABLE b (a INT REFERENCES a (id))`,
		`INSERT INTO a VALUES (1), (2)`, `INSERT INTO b VALUES (2)`)
	dump := mustExport(t, m, src)
	whole := dump.Tables[0].Rows
	dump.Tables[0].Rows = whole[:1]
	if err := m.RestoreScope(ctx, dst, dump); err == nil {
		t.Fatal("a row without its parent was accepted")
	}
	if _, err := m.Query(ctx, dst, `SELECT * FROM a`, nil); err == nil {
		t.Error("the tables stayed after their foreign key failed")
	}
	dump.Tables[0].Rows = whole
	if err := m.RestoreScope(ctx, dst, dump); err != nil {
		t.Fatalf("the next restore: %v", err)
	}
}

// The schema statements run under the restore's time limit too, not under the one
// of an agent's statement.
func TestRestoreScope_PostgresSchemaStatementsOutliveTheAgentsTimeout(t *testing.T) {
	m, _ := pgTestManager(t, Config{StatementTimeoutMS: 500})
	ctx, src, dst := context.Background(), agentKey("t1", "src"), agentKey("t1", "dst")
	mustExec(t, m, src, `CREATE TABLE a (id INT)`, `INSERT INTO a VALUES (1)`)
	dump := mustExport(t, m, src)
	schema, _, err := m.pgNames(src.wholeScope())
	if err != nil {
		t.Fatal(err)
	}
	dump.PostDDL = append(dump.PostDDL, `ALTER TABLE `+q(schema)+`.a ADD CONSTRAINT slow CHECK (pg_sleep(1) IS NOT NULL)`)
	if err := m.RestoreScope(ctx, dst, dump); err != nil {
		t.Fatalf("a slow constraint: %v", err)
	}
}
