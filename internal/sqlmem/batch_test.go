package sqlmem

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// bothTiers runs fn on a sqlite Manager and on a postgres one; the postgres
// half skips without LOOMCYCLE_TEST_SQLMEM_PG_DSN.
func bothTiers(t *testing.T, cfg Config, fn func(t *testing.T, m *Manager, ph func(n int) string)) {
	t.Run("sqlite", func(t *testing.T) {
		fn(t, newTestManager(t, cfg), func(int) string { return "?" })
	})
	t.Run("postgres", func(t *testing.T) {
		m, _ := pgTestManager(t, cfg)
		fn(t, m, func(n int) string { return "$" + string(rune('0'+n)) })
	})
}

func userKey(tenant, user string) ScopeKey {
	return ScopeKey{Tenant: tenant, Scope: "user", ScopeID: user}
}

func batchRowCount(t *testing.T, m *Manager, key ScopeKey, table string) int64 {
	t.Helper()
	res, err := m.Query(context.Background(), key, "SELECT count(*) FROM "+table, nil)
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	n, ok := res.Rows[0][0].(int64)
	if !ok {
		t.Fatalf("count type %T", res.Rows[0][0])
	}
	return n
}

func TestBatch_CommitsEveryStatementAndReturnsResultsInOrder(t *testing.T) {
	bothTiers(t, Config{}, func(t *testing.T, m *Manager, ph func(int) string) {
		ctx := context.Background()
		key := userKey("t1", "batch-commit")
		if _, err := m.Exec(ctx, key, "CREATE TABLE reg (id INTEGER PRIMARY KEY, name TEXT)", nil, 0); err != nil {
			t.Fatalf("create: %v", err)
		}
		res, err := m.Batch(ctx, key, []BatchStatement{
			{Statement: "INSERT INTO reg (id, name) VALUES (" + ph(1) + ", " + ph(2) + ")", Args: []any{1, "a"}},
			{Statement: "UPDATE reg SET name = 'b' WHERE id = 1"},
			{Statement: "SELECT id, name FROM reg"},
		}, false, 0)
		if err != nil {
			t.Fatalf("batch: %v", err)
		}
		if len(res) != 3 || res[0].Exec == nil || res[0].Exec.RowsAffected != 1 || res[1].Exec == nil || res[2].Query == nil {
			t.Fatalf("results = %+v", res)
		}
		if got := res[2].Query.Rows; len(got) != 1 || got[0][1] != "b" {
			t.Fatalf("select inside the batch saw %v, want the batch's own update", got)
		}
		if n := batchRowCount(t, m, key, "reg"); n != 1 {
			t.Fatalf("rows after commit = %d, want 1", n)
		}
	})
}

func TestBatch_RollsBackEverythingWhenTheSecondStatementFails(t *testing.T) {
	bothTiers(t, Config{}, func(t *testing.T, m *Manager, _ func(int) string) {
		ctx := context.Background()
		key := userKey("t1", "batch-rollback")
		if _, err := m.Exec(ctx, key, "CREATE TABLE reg (id INTEGER PRIMARY KEY, name TEXT)", nil, 0); err != nil {
			t.Fatalf("create: %v", err)
		}
		_, err := m.Batch(ctx, key, []BatchStatement{
			{Statement: "INSERT INTO reg (id, name) VALUES (1, 'a')"},
			{Statement: "INSERT INTO reg (id, name) VALUES (1, 'dup')"},
			{Statement: "INSERT INTO reg (id, name) VALUES (2, 'b')"},
		}, false, 0)
		var be *BatchError
		if !errors.As(err, &be) || be.Index != 1 {
			t.Fatalf("err = %v, want a BatchError at statement 1", err)
		}
		if got := SQLState(err); got != "23505" {
			t.Fatalf("SQLState = %q, want 23505 (unique violation) on both tiers", got)
		}
		if n := batchRowCount(t, m, key, "reg"); n != 0 {
			t.Fatalf("rows after a failed batch = %d, want 0 (statement 0 rolled back)", n)
		}
		if m.txns.open != nil && len(m.txns.open) != 0 {
			t.Fatalf("a failed batch left %d open transactions", len(m.txns.open))
		}
	})
}

func TestBatch_ReadOnlyRefusesAWriteBeforeAnythingRuns(t *testing.T) {
	bothTiers(t, Config{}, func(t *testing.T, m *Manager, _ func(int) string) {
		ctx := context.Background()
		key := userKey("t1", "batch-ro")
		if _, err := m.Exec(ctx, key, "CREATE TABLE reg (id INTEGER)", nil, 0); err != nil {
			t.Fatalf("create: %v", err)
		}
		_, err := m.Batch(ctx, key, []BatchStatement{
			{Statement: "SELECT count(*) FROM reg"},
			{Statement: "INSERT INTO reg VALUES (1)"},
		}, true, 0)
		var be *BatchError
		if !errors.As(err, &be) || be.Index != 1 || !errors.Is(err, ErrReadOnlyBatch) {
			t.Fatalf("err = %v, want ErrReadOnlyBatch at statement 1", err)
		}
		res, err := m.Batch(ctx, key, []BatchStatement{{Statement: "SELECT count(*) FROM reg"}, {Statement: "SELECT 1"}}, true, 0)
		if err != nil || len(res) != 2 || res[0].Query == nil || res[1].Query == nil {
			t.Fatalf("read-only batch of reads: res=%+v err=%v", res, err)
		}
		if n := batchRowCount(t, m, key, "reg"); n != 0 {
			t.Fatalf("rows = %d, want 0", n)
		}
	})
}

func TestBatch_RefusesMoreStatementsThanTheLimit(t *testing.T) {
	m := newTestManager(t, Config{MaxBatchStatements: 2})
	stmts := []BatchStatement{{Statement: "SELECT 1"}, {Statement: "SELECT 2"}, {Statement: "SELECT 3"}}
	_, err := m.Batch(context.Background(), userKey("t1", "batch-limit"), stmts, false, 0)
	var st *ErrStatement
	if !errors.As(err, &st) || !strings.Contains(err.Error(), "at most 2") {
		t.Fatalf("err = %v, want a statement refusal naming the limit", err)
	}
	if _, err := m.Batch(context.Background(), userKey("t1", "batch-limit"), nil, false, 0); err == nil {
		t.Fatal("an empty batch ran")
	}
}

func TestBatch_QuotaRefusalIsAQuotaError(t *testing.T) {
	m := newTestManager(t, Config{})
	ctx := context.Background()
	key := userKey("t1", "batch-quota")
	if _, err := m.Exec(ctx, key, "CREATE TABLE reg (id INTEGER)", nil, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err := m.Batch(ctx, key, []BatchStatement{{Statement: "INSERT INTO reg VALUES (1)"}}, false, 1)
	var qe *QuotaError
	if !errors.As(err, &qe) {
		t.Fatalf("err = %v, want a QuotaError", err)
	}
	if !strings.Contains(err.Error(), "scope is at its quota") {
		t.Fatalf("quota text changed: %v", err)
	}
}

func TestIsDefineStatement_ClassifiesTheLeadingKeyword(t *testing.T) {
	for stmt, want := range map[string]bool{
		"CREATE TABLE t (x INT)":             true,
		"  drop table t":                     true,
		"/* note */ ALTER TABLE t ADD y INT": true,
		"-- c\nDROP TABLE t":                 true,
		"-- c\rDROP TABLE t":                 true,
		"INSERT INTO t VALUES (1)":           false,
		"WITH x AS (SELECT 1) DELETE FROM t": false,
		"SELECT 'drop table t'":              false,
		"":                                   false,
	} {
		if got := IsDefineStatement(stmt); got != want {
			t.Errorf("IsDefineStatement(%q) = %v, want %v", stmt, got, want)
		}
	}
}

func TestSchema_ListsTablesColumnsAndIndexes(t *testing.T) {
	bothTiers(t, Config{}, func(t *testing.T, m *Manager, _ func(int) string) {
		ctx := context.Background()
		key := userKey("t1", "schema")
		if got, err := m.Schema(ctx, key); err != nil || len(got) != 0 {
			t.Fatalf("schema of an unwritten scope = %+v, %v; want none", got, err)
		}
		for _, s := range []string{
			"CREATE TABLE reg (id INTEGER PRIMARY KEY, name TEXT NOT NULL, note TEXT)",
			"CREATE UNIQUE INDEX reg_name ON reg (name)",
			"CREATE TABLE hist (id INTEGER, at TEXT)",
		} {
			if _, err := m.Exec(ctx, key, s, nil, 0); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
		got, err := m.Schema(ctx, key)
		if err != nil {
			t.Fatalf("schema: %v", err)
		}
		if len(got) != 2 || got[0].Name != "hist" || got[1].Name != "reg" {
			t.Fatalf("tables = %+v, want hist and reg", got)
		}
		reg := got[1]
		if len(reg.Columns) != 3 || reg.Columns[0].Name != "id" || !reg.Columns[0].PrimaryKey || !reg.Columns[1].NotNull || reg.Columns[2].NotNull {
			t.Fatalf("reg columns = %+v", reg.Columns)
		}
		var found bool
		for _, ix := range reg.Indexes {
			if ix.Name == "reg_name" {
				found = ix.Unique && len(ix.Columns) == 1 && ix.Columns[0] == "name"
			}
		}
		if !found {
			t.Fatalf("reg indexes = %+v, want the unique reg_name on (name)", reg.Indexes)
		}
	})
}
