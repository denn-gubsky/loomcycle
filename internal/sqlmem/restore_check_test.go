package sqlmem

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The restore rule (restore_check.go), run on both tiers: a scope is restored
// whole or not at all, and a table's rows are compared, not only counted.

// restoreRuleManagers runs fn on sqlite, and on postgres when a test database
// is configured.
func restoreRuleManagers(t *testing.T, fn func(t *testing.T, m *Manager)) {
	t.Run("sqlite", func(t *testing.T) { fn(t, newTestManager(t, Config{})) })
	t.Run("postgres", func(t *testing.T) {
		m, _ := pgTestManager(t, Config{})
		fn(t, m)
	})
}

func mustExec(t *testing.T, m *Manager, key ScopeKey, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := m.Exec(context.Background(), key, s, nil, 0); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func column(t *testing.T, m *Manager, key ScopeKey, query string) []string {
	t.Helper()
	res, err := m.Query(context.Background(), key, query, nil)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	out := []string{}
	for _, r := range res.Rows {
		out = append(out, fmt.Sprint(r[0]))
	}
	return out
}

func wantSkipped(t *testing.T, err error, want ...SkippedTable) {
	t.Helper()
	var skipped *RestoreSkippedError
	if !errors.As(err, &skipped) {
		t.Fatalf("RestoreScope = %v; want a *RestoreSkippedError", err)
	}
	if !reflect.DeepEqual(skipped.Tables, want) {
		t.Errorf("skipped tables = %v, want %v", skipped.Tables, want)
	}
}

func mustExport(t *testing.T, m *Manager, key ScopeKey) *ScopeDump {
	t.Helper()
	dump, err := m.ExportScope(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return dump
}

func TestRestoreScope_WritesNothingWhenALiveTableLacksDumpedRows(t *testing.T) {
	restoreRuleManagers(t, func(t *testing.T, m *Manager) {
		ctx, key := context.Background(), agentKey("t1", "writer")
		mustExec(t, m, key,
			`CREATE TABLE docs (id TEXT PRIMARY KEY)`, `CREATE TABLE tags (doc TEXT)`, `CREATE TABLE gone (id TEXT)`,
			`INSERT INTO docs VALUES ('kept'), ('lost')`, `INSERT INTO tags VALUES ('lost')`)
		dump := mustExport(t, m, key)
		mustExec(t, m, key, `DELETE FROM docs WHERE id = 'lost'`, `DELETE FROM tags`, `DROP TABLE gone`)

		wantSkipped(t, m.RestoreScope(ctx, key, dump), SkippedTable{"docs", SkipHasRows})
		if got := column(t, m, key, `SELECT id FROM docs`); !reflect.DeepEqual(got, []string{"kept"}) {
			t.Errorf("docs = %v, want the live row only", got)
		}
		if got := column(t, m, key, `SELECT doc FROM tags`); len(got) != 0 {
			t.Errorf("tags = %v; the tag of a document that is not there came back", got)
		}
		if _, err := m.Query(ctx, key, `SELECT * FROM gone`, nil); err == nil {
			t.Error("a skipped scope got a table back")
		}
	})
}

func TestRestoreScope_FillsEmptyTablesWhenTheOthersHoldEveryRow(t *testing.T) {
	restoreRuleManagers(t, func(t *testing.T, m *Manager) {
		ctx, key := context.Background(), agentKey("t1", "writer")
		mustExec(t, m, key,
			`CREATE TABLE docs (id TEXT PRIMARY KEY)`, `CREATE TABLE tags (doc TEXT)`, `CREATE TABLE later (id TEXT)`,
			`INSERT INTO docs VALUES ('a'), ('b')`, `INSERT INTO tags VALUES ('a'), ('a')`)
		dump := mustExport(t, m, key)
		// Lost one table whole; the scope went on in the others.
		mustExec(t, m, key, `DELETE FROM tags`, `INSERT INTO docs VALUES ('new')`, `INSERT INTO later VALUES ('x')`)
		for i := 0; i < 2; i++ {
			if err := m.RestoreScope(ctx, key, dump); err != nil {
				t.Fatalf("restore %d: %v", i, err)
			}
		}
		if got := column(t, m, key, `SELECT doc FROM tags`); !reflect.DeepEqual(got, []string{"a", "a"}) {
			t.Errorf("tags = %v, want both rows, once", got)
		}
		if got := column(t, m, key, `SELECT id FROM docs ORDER BY id`); !reflect.DeepEqual(got, []string{"a", "b", "new"}) {
			t.Errorf("docs = %v", got)
		}
		// One of two equal rows gone is a row missing.
		mustExec(t, m, key, `DELETE FROM tags`, `INSERT INTO tags VALUES ('a'), ('b')`)
		wantSkipped(t, m.RestoreScope(ctx, key, dump), SkippedTable{"tags", SkipHasRows})
	})
}

func TestRestoreScope_AnEditedRowIsNotTheDumpedRow(t *testing.T) {
	restoreRuleManagers(t, func(t *testing.T, m *Manager) {
		key := agentKey("t1", "writer")
		mustExec(t, m, key, `CREATE TABLE docs (id TEXT PRIMARY KEY, title TEXT)`, `INSERT INTO docs VALUES ('a', 'old')`)
		dump := mustExport(t, m, key)
		mustExec(t, m, key, `UPDATE docs SET title = 'new'`)
		wantSkipped(t, m.RestoreScope(context.Background(), key, dump), SkippedTable{"docs", SkipHasRows})
		if got := column(t, m, key, `SELECT title FROM docs`); !reflect.DeepEqual(got, []string{"new"}) {
			t.Errorf("title = %v, want the live one", got)
		}
	})
}

// The document plane counts like the agent plane, and neither is written when
// the other is in the way.
func TestRestoreScope_ADocumentTableInTheWayStopsBothPlanes(t *testing.T) {
	restoreRuleManagers(t, func(t *testing.T, m *Manager) {
		ctx, key, doc := context.Background(), agentKey("t1", "writer"), m.DocPlane()
		mustExec(t, m, key, `CREATE TABLE notes (body TEXT)`, `INSERT INTO notes VALUES ('n')`)
		mustExec(t, doc, key, `CREATE TABLE chunks (id TEXT)`, `INSERT INTO chunks VALUES ('c1'), ('c2')`)
		if err := doc.AdoptAgentTables(ctx, key, []string{"chunks"}); err != nil {
			t.Fatal(err)
		}
		dump := mustExport(t, m, key)
		mustExec(t, m, key, `DELETE FROM notes`)
		mustExec(t, doc, key, `DELETE FROM chunks WHERE id = 'c2'`)

		wantSkipped(t, m.RestoreScope(ctx, key, dump), SkippedTable{"chunks", SkipHasRows})
		if got := column(t, m, key, `SELECT body FROM notes`); len(got) != 0 {
			t.Errorf("the agent plane was restored without its documents: %v", got)
		}
		// With the documents gone whole, both planes come back.
		mustExec(t, doc, key, `DELETE FROM chunks`)
		if err := m.RestoreScope(ctx, key, dump); err != nil {
			t.Fatal(err)
		}
		if n, c := column(t, m, key, `SELECT body FROM notes`), column(t, doc, key, `SELECT id FROM chunks ORDER BY id`); len(n) != 1 || len(c) != 2 {
			t.Errorf("after the restore: notes %v, chunks %v", n, c)
		}
	})
}

// A dump from before the split puts document tables on the agent plane. A scope
// that already has its document plane drops them there unread, so such a restore
// must not count unless the document plane holds the rows already.
func TestRestoreScope_AnOldDumpIntoASplitScope(t *testing.T) {
	restoreRuleManagers(t, func(t *testing.T, m *Manager) {
		ctx, key, doc := context.Background(), agentKey("t1", "writer"), m.DocPlane()
		mustExec(t, doc, key, `CREATE TABLE chunks (id TEXT)`, `INSERT INTO chunks VALUES ('c1')`)
		if err := doc.AdoptAgentTables(ctx, key, []string{"chunks"}); err != nil {
			t.Fatal(err)
		}
		dump := mustExport(t, m, key)
		dump.DocTail = nil

		if err := m.RestoreScope(ctx, key, dump); err != nil {
			t.Fatalf("every row is on the document plane: %v", err)
		}
		mustExec(t, doc, key, `DELETE FROM chunks`)
		wantSkipped(t, m.RestoreScope(ctx, key, dump), SkippedTable{"chunks", SkipDocumentsMoved})
		mustExec(t, doc, key, `INSERT INTO chunks VALUES ('other')`)
		wantSkipped(t, m.RestoreScope(ctx, key, dump), SkippedTable{"chunks", SkipHasRows})
	})
}

// A scope not yet split keeps its documents on the agent plane; restoring the
// document plane would leave them behind for good.
func TestRestoreScope_UnmovedDocumentsStopADocumentPlaneRestore(t *testing.T) {
	restoreRuleManagers(t, func(t *testing.T, m *Manager) {
		ctx, src, doc := context.Background(), agentKey("t1", "src"), m.DocPlane()
		mustExec(t, doc, src, `CREATE TABLE chunks (id TEXT)`, `INSERT INTO chunks VALUES ('c1')`)
		if err := doc.AdoptAgentTables(ctx, src, []string{"chunks"}); err != nil {
			t.Fatal(err)
		}
		dump := mustExport(t, m, src)

		old := agentKey("t1", "src") // the same scope, in the old layout
		if _, err := m.DropScope(ctx, old); err != nil {
			t.Fatal(err)
		}
		mustExec(t, m, old, `CREATE TABLE chunks (id TEXT)`, `INSERT INTO chunks VALUES ('c1'), ('since')`)
		wantSkipped(t, m.RestoreScope(ctx, old, dump), SkippedTable{"chunks", SkipHasRows})
		if got := column(t, m, old, `SELECT id FROM chunks`); len(got) != 2 {
			t.Errorf("the unmoved documents = %v, want both", got)
		}
	})
}

// A value the driver hands back in another Go type still equals its dumped form.
func TestRestoreScope_SQLiteTypedColumnsCompareEqual(t *testing.T) {
	m, key := newTestManager(t, Config{}), agentKey("t1", "writer")
	mustExec(t, m, key, `CREATE TABLE v (a DATETIME, b BOOLEAN, c REAL, d BLOB, e INTEGER, f)`,
		`INSERT INTO v VALUES ('2026-12-27 10:00:00', 1, 5.0, x'00ff', 9007199254740993, NULL)`,
		`INSERT INTO v VALUES (NULL, 0, 0.1, x'', -1, 'text')`)
	dump := mustExport(t, m, key)
	for i := 0; i < 2; i++ {
		if err := m.RestoreScope(context.Background(), key, dump); err != nil {
			t.Fatalf("over the source: %v", err)
		}
	}
	dst := newTestManager(t, Config{})
	for i := 0; i < 2; i++ {
		if err := dst.RestoreScope(context.Background(), key, dump); err != nil {
			t.Fatalf("restore %d into a fresh one: %v", i, err)
		}
	}
}

// A dump taken in a session of another time zone prints the same instant
// otherwise; the rows are still the same.
func TestRestoreScope_PostgresComparesValuesNotTheirText(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx, key := context.Background(), agentKey("t1", "writer")
	mustExec(t, m, key, `CREATE TABLE v (id INT, at TIMESTAMPTZ)`, `INSERT INTO v VALUES (1, '2026-12-27 10:00:00+00'), (1, '2026-12-27 10:00:00+00')`)
	dump := mustExport(t, m, key)
	for _, r := range dump.Tables[0].Rows {
		r[1] = "2026-12-27 15:30:00+05:30"
	}
	if err := m.RestoreScope(ctx, key, dump); err != nil {
		t.Fatalf("the same instants: %v", err)
	}
	dump.Tables[0].Rows[1][1] = "2026-12-27 15:30:01+05:30"
	wantSkipped(t, m.RestoreScope(ctx, key, dump), SkippedTable{"v", SkipHasRows})
}

// A load that fails leaves the plane's tables empty, so the next restore is not
// stopped by its own leftovers.
func TestRestoreScope_PostgresAFailedLoadLeavesNothing(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx, key := context.Background(), agentKey("t1", "writer")
	mustExec(t, m, key, `CREATE TABLE a (id INT)`, `CREATE TABLE b (id INT)`, `INSERT INTO a VALUES (1), (2)`, `INSERT INTO b VALUES (1), (2)`)
	dump := mustExport(t, m, key)
	mustExec(t, m, key, `DELETE FROM a`, `DELETE FROM b`)
	dump.Tables[1].Rows[1][0] = "not a number"
	if err := m.RestoreScope(ctx, key, dump); err == nil {
		t.Fatal("a row that cannot be loaded was accepted")
	}
	if got := column(t, m, key, `SELECT id FROM a UNION ALL SELECT id FROM b`); len(got) != 0 {
		t.Errorf("rows left behind: %v", got)
	}
	dump.Tables[1].Rows[1][0] = "2"
	if err := m.RestoreScope(ctx, key, dump); err != nil {
		t.Fatalf("the next restore: %v", err)
	}
}

// A second restore into a scope that has gone on must not wind its id counter
// back to ids already used.
func TestRestoreScope_PostgresNeverWindsASequenceBack(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx, key := context.Background(), agentKey("t1", "writer")
	mustExec(t, m, key, `CREATE TABLE n (id SERIAL PRIMARY KEY, v TEXT)`, `INSERT INTO n (v) VALUES ('a')`)
	dump := mustExport(t, m, key)
	mustExec(t, m, key, `INSERT INTO n (v) VALUES ('b')`, `INSERT INTO n (v) VALUES ('c')`)
	if err := m.RestoreScope(ctx, key, dump); err != nil {
		t.Fatal(err)
	}
	mustExec(t, m, key, `INSERT INTO n (v) VALUES ('d')`)
	if got := column(t, m, key, `SELECT id FROM n ORDER BY id`); !reflect.DeepEqual(got, []string{"1", "2", "3", "4"}) {
		t.Errorf("ids = %v", got)
	}
}

// A view under a table's name runs its author's query when it is read. It is
// reported and never read: this one fails if it is.
func TestRestoreScope_AViewUnderATableNameIsNotRead(t *testing.T) {
	for tier, view := range map[string]string{
		"sqlite":   `CREATE VIEW docs AS SELECT abs(-9223372036854775808) AS id`,
		"postgres": `CREATE VIEW docs AS SELECT (1 / (random() * 0)::int)::text AS id`,
	} {
		t.Run(tier, func(t *testing.T) {
			var m *Manager
			if tier == "sqlite" {
				m = newTestManager(t, Config{})
			} else {
				m, _ = pgTestManager(t, Config{})
			}
			key := agentKey("t1", "writer")
			mustExec(t, m, key, `CREATE TABLE docs (id TEXT)`, `CREATE TABLE tags (doc TEXT)`, `INSERT INTO docs VALUES ('a')`, `INSERT INTO tags VALUES ('a')`)
			dump := mustExport(t, m, key)
			mustExec(t, m, key, `DROP TABLE docs`, `DELETE FROM tags`, view)
			if _, err := m.Query(context.Background(), key, `SELECT * FROM docs`, nil); err == nil {
				t.Fatal("reading the view succeeds; this test needs one that fails")
			}
			wantSkipped(t, m.RestoreScope(context.Background(), key, dump), SkippedTable{"docs", SkipNotATable})
			if got := column(t, m, key, `SELECT doc FROM tags`); len(got) != 0 {
				t.Errorf("tags = %v, want nothing written", got)
			}
		})
	}
}

// Row security that applies to the scope's own role hides rows and runs a policy,
// so such a table is not read. Without FORCE none applies to the owner.
func TestRestoreScope_PostgresRowSecurityInForceIsNotRead(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx, key := context.Background(), agentKey("t1", "writer")
	mustExec(t, m, key, `CREATE TABLE docs (id TEXT)`, `INSERT INTO docs VALUES ('a')`)
	dump := mustExport(t, m, key)
	mustExec(t, m, key, `ALTER TABLE docs ENABLE ROW LEVEL SECURITY`)
	if err := m.RestoreScope(ctx, key, dump); err != nil {
		t.Fatalf("no policy applies to the owner: %v", err)
	}
	mustExec(t, m, key, `ALTER TABLE docs FORCE ROW LEVEL SECURITY`)
	wantSkipped(t, m.RestoreScope(ctx, key, dump), SkippedTable{"docs", SkipNotATable})
}

// A scope cannot hold a restore up without end: its time is bounded, the error
// says so, and nothing is written.
func TestRestoreScope_StopsAtItsDeadline(t *testing.T) {
	restoreRuleManagers(t, func(t *testing.T, m *Manager) {
		ctx, key := context.Background(), agentKey("t1", "writer")
		mustExec(t, m, key, `CREATE TABLE docs (id TEXT)`, `INSERT INTO docs VALUES ('a')`)
		dump := mustExport(t, m, key)
		mustExec(t, m, key, `DELETE FROM docs`)
		limit := time.Nanosecond
		if b, ok := m.backend.(*postgresBackend); ok {
			// Someone holds the table locked: only the deadline ends the wait.
			schema, role, err := b.names.names(key)
			if err != nil {
				t.Fatal(err)
			}
			sc, err := b.acquireScope(ctx, key.Tenant, role)
			if err != nil {
				t.Fatal(err)
			}
			defer b.releaseScope(sc)
			tx, err := sc.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, `LOCK TABLE `+q(schema)+`.docs IN ACCESS EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = tx.Rollback()
				if err := m.RestoreScope(ctx, key, dump); err != nil {
					t.Errorf("the restore after the lock is gone: %v", err)
				}
			}()
			limit = 2 * time.Second
		}
		err := m.restoreWithin(ctx, key, dump, limit)
		if err == nil || !strings.Contains(err.Error(), "was stopped after") {
			t.Fatalf("restore = %v, want it stopped at its deadline", err)
		}
		var skipped *RestoreSkippedError
		if errors.As(err, &skipped) {
			t.Error("a restore out of time is reported as skipped for its rows")
		}
		if _, ok := m.backend.(*sqliteBackend); ok {
			if got := column(t, m, key, `SELECT id FROM docs`); len(got) != 0 {
				t.Errorf("docs = %v, want nothing written", got)
			}
		}
	})
}
