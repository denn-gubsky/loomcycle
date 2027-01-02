package builtin

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// Most tests get their document tables as a copy of the first scope provisioned
// (sqlmemtest). These hold the copy to what provisioning makes.

// scopeFileDump lists the schema, the row counts and the split mark of the one
// document file under root.
func scopeFileDump(t *testing.T, root string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(root, "*", "*", "*.doc.db"))
	if err != nil || len(files) != 1 {
		t.Fatalf("document files under the root: %v (%v), want one", files, err)
	}
	db, err := sql.Open("sqlite", files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	column := func(q string) []string {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := column(`SELECT type || ' ' || name || ' ' || coalesce(sql, '') FROM sqlite_master ORDER BY type, name`)
	for _, table := range column(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`) {
		out = append(out, column(fmt.Sprintf(`SELECT '%s rows: ' || count(*) FROM %q`, table, table))...)
	}
	return append(out, column(`SELECT 'user_version ' || user_version FROM pragma_user_version`)...)
}

// documentOn is a Document over a Manager opened by open on root.
func documentOn(t *testing.T, root string, open func(sqlmem.Config) (*sqlmem.Manager, error)) *Document {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := open(sqlmem.Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return &Document{Store: s, SqlMem: mgr, Bus: channels.NewBus()}
}

func TestDocSchemaTemplate_ACopyIsWhatProvisioningMakes(t *testing.T) {
	_, ctx, _ := documentFixture(t)
	key := sqlmem.ScopeKey{Tenant: "tnt", Scope: "user", ScopeID: "u1"}
	provision := func(root string, open func(sqlmem.Config) (*sqlmem.Manager, error)) []string {
		d := documentOn(t, root, open)
		if err := d.ensureSchema(ctx, key); err != nil {
			t.Fatal(err)
		}
		if err := d.SqlMem.Close(); err != nil {
			t.Fatal(err)
		}
		return scopeFileDump(t, root)
	}
	want := provision(t.TempDir(), sqlmem.New)
	_ = provision(t.TempDir(), sqlmemtest.New) // the process has a template from here on
	got := provision(t.TempDir(), sqlmemtest.New)
	if len(want) < 50 || !slices.Equal(got, want) {
		t.Errorf("the copied scope differs from a provisioned one:\n got %q\nwant %q", got, want)
	}
}

// A scope that holds anything is provisioned the ordinary way: a copy would drop
// its rows, or skip the move of an old scope's document tables.
func TestDocSchemaTemplate_AScopeWithAFileIsNotReplaced(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	if _, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"first"}`); r.IsError {
		t.Fatal(r.Text) // the process has a template from here on
	}
	key := sqlmem.ScopeKey{Tenant: "tnt", Scope: "user", ScopeID: "u1"}

	t.Run("document rows survive a reopen", func(t *testing.T) {
		root := t.TempDir()
		before := documentOn(t, root, sqlmemtest.New)
		if _, r := docExec(t, before, ctx, `{"op":"create_document","scope":"user","title":"kept"}`); r.IsError {
			t.Fatal(r.Text)
		}
		if err := before.SqlMem.Close(); err != nil {
			t.Fatal(err)
		}
		after := documentOn(t, root, sqlmemtest.New)
		if err := after.ensureSchema(ctx, key); err != nil {
			t.Fatal(err)
		}
		res, err := after.query(ctx, key, `SELECT count(*) FROM documents WHERE title = ?`, "kept")
		if err != nil || asInt(res.Rows[0][0]) != 1 {
			t.Errorf("the reopened scope holds %+v (%v), want the document made before", res, err)
		}
		// Provisioning that reopened scope must not have made it the template.
		other := documentOn(t, t.TempDir(), sqlmemtest.New)
		if err := other.ensureSchema(ctx, key); err != nil {
			t.Fatal(err)
		}
		res, err = other.query(ctx, key, `SELECT count(*) FROM documents`)
		if err != nil || asInt(res.Rows[0][0]) != 0 {
			t.Errorf("a new scope holds %+v documents (%v), want none", res, err)
		}
	})

	t.Run("an old scope's document tables are moved", func(t *testing.T) {
		d := documentOn(t, t.TempDir(), sqlmemtest.New)
		if err := d.provisionTables(provisioning(ctx), key.AgentPlane()); err != nil {
			t.Fatal(err)
		}
		if _, err := d.SqlMem.Exec(context.Background(), key,
			`INSERT INTO documents (id, title, root_chunk_id, created_at, updated_at) VALUES ('d1', 'old', 'c1', 0, 0)`, nil, 0); err != nil {
			t.Fatal(err)
		}
		if err := d.ensureSchema(ctx, key); err != nil {
			t.Fatal(err)
		}
		res, err := d.query(ctx, key, `SELECT count(*) FROM documents WHERE id = 'd1'`)
		if err != nil || asInt(res.Rows[0][0]) != 1 {
			t.Errorf("the document plane holds %+v (%v), want the old scope's document", res, err)
		}
	})
}
