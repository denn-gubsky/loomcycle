package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IR §4.10: a table takes its rows from a read-only query, run with the
// run's own authority when the tree arrives and written to the data model.

func rowsFixture(t *testing.T) (*fluidFixture, context.Context, func(string)) {
	t.Helper()
	f := newFluidFixture(t)
	mgr, err := sqlmem.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	f.surface.Memory = &Memory{Store: f.st, SqlMem: mgr}
	ctx := tools.UpdateRunPolicy(f.runCtx(t, "alice", "", wsSurface), func(p *tools.RunPolicy) {
		p.Tools = append(p.Tools, "Surface", "Memory")
		p.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"user"}}
	})
	exec := func(stmt string) {
		t.Helper()
		in, _ := json.Marshal(map[string]string{"op": "sql_exec", "scope": "user", "statement": stmt})
		if res, err := f.surface.Memory.Execute(ctx, in); err != nil || res.IsError {
			t.Fatalf("%s: %v %s", stmt, err, res.Text)
		}
	}
	exec(`CREATE TABLE orders (id INTEGER, who TEXT)`)
	exec(`INSERT INTO orders VALUES (1, 'ann'), (2, '<b>bo</b>'), (3, 'cy')`)
	f.mustOK(t, ctx, `{"op":"open","name":"shop"}`)
	return f, ctx, exec
}

func rowsTable(id, path, query, more string) string {
	q, _ := json.Marshal(query)
	return `{"id":"` + id + `","type":"table","columns":[{"key":"id"},{"key":"who"}],"from":{"rows":"` + path + `"},"src":{"sql":{"scope":"user","query":` + string(q) + `}}` + more + `}`
}

func screenOf(nodes ...string) string {
	return `{"id":"s","type":"screen","children":[` + strings.Join(nodes, ",") + `]}`
}

const allOrders = `SELECT id, who FROM orders ORDER BY id`

func TestSurfaceRows_AreReadIntoTheDataAndKept(t *testing.T) {
	f, ctx, exec := rowsFixture(t)
	out := f.surfaceOK(t, ctx, `{"op":"open","workspace":"shop","data":{"title":"Orders"},"tree":`+screenOf(
		rowsTable("t", "/shop/orders", allOrders, `,"max_rows":2`), `{"id":"b","type":"button","label":"Go"}`)+`}`)
	if got, _ := json.Marshal(out["rows"]); string(got) != `{"t":{"count":2,"more":true}}` {
		t.Errorf("the agent is told %s", got)
	}
	d := f.storedData(t, ctx, "shop")
	const two = `{"shop":{"orders":[{"id":1,"who":"ann"},{"id":2,"who":"\u003cb\u003ebo\u003c/b\u003e"}]},"title":"Orders"}`
	if got := dataJSON(t, d); got != two || d.Rev != 1 {
		t.Errorf("data at rev %d = %s", d.Rev, got)
	}

	// Another change keeps the rows; the source sent again reads anew.
	exec(`DELETE FROM orders WHERE id = 1`)
	f.surfaceOK(t, ctx, `{"op":"patch","workspace":"shop","ops":[{"op":"update","id":"b","props":{"label":"On"}}]}`)
	if got := dataJSON(t, f.storedData(t, ctx, "shop")); got != two {
		t.Errorf("an unrelated patch made the data %s", got)
	}
	f.surfaceOK(t, ctx, `{"op":"patch","workspace":"shop","ops":[{"op":"update","id":"t","props":{"src":{"sql":{"scope":"user","query":"SELECT id FROM orders ORDER BY id"}}}}]}`)
	if got := dataJSON(t, f.storedData(t, ctx, "shop")); got != `{"shop":{"orders":[{"id":2},{"id":3}]},"title":"Orders"}` {
		t.Errorf("the source sent again made the data %s", got)
	}
}

// A render that replaces the data runs the queries again though it sends the
// time the core wrote: their rows went with the old data.
func TestSurfaceRows_ReplacedDataIsReadAgain(t *testing.T) {
	f, ctx, _ := rowsFixture(t)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"shop","tree":`+screenOf(rowsTable("t", "/o", allOrders, ""))+`}`)
	tree, _ := f.storedTree(t, ctx, "shop")
	raw, _ := json.Marshal(tree.Root)
	f.surfaceOK(t, ctx, `{"op":"render","workspace":"shop","data":{"x":1},"tree":`+string(raw)+`}`)
	if got := dataJSON(t, f.storedData(t, ctx, "shop")); !strings.Contains(got, `"who":"cy"`) || !strings.Contains(got, `"x":1`) {
		t.Errorf("data = %s", got)
	}
}

func TestSurfaceRows_AreRefused(t *testing.T) {
	f, ctx, _ := rowsFixture(t)
	table := func(query string) string { return rowsTable("t", "/o", query, "") }
	without := tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.Tools = []string{"Surface"} })
	noScope := tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.SqlMem = tools.SqlMemPolicyValue{} })
	hooked := tools.WithHookPreCheck(ctx, func(_ context.Context, tool string, in json.RawMessage) (tools.Result, bool) {
		return tools.Result{Text: "no " + tool, IsError: true}, !strings.Contains(string(in), "sql_query")
	})
	for _, c := range []struct {
		name, tree, want string
		ctx              context.Context
	}{
		{"no Memory tool", table(allOrders), "needs the Memory tool", without},
		{"no sql scope", table(allOrders), "sql_scopes", noScope},
		{"a hook's refusal", table(allOrders), "refused by a Memory hook: no Memory", hooked},
		{"a write", table(`DELETE FROM orders`), "", ctx},
		{"two columns of one name", table(`SELECT id, who AS id FROM orders`), "name them apart", ctx},
		{"over the data's bytes", table(`SELECT id, hex(zeroblob(40000)) AS who FROM orders`), "over 65536", ctx},
		{"no place for the rows", strings.Replace(table(allOrders), `"from":{"rows":"/o"},`, "", 1), "needs from.rows", ctx},
		{"the feeds' place", strings.Replace(table(allOrders), "/o", "/_feeds/x", 1), "feeds' own", ctx},
		{"two queries at one place", table(allOrders) + "," + rowsTable("u", "/o/x", `SELECT 1 AS id`, ""), "its own place", ctx},
		{"in a reaction", `{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"replace","id":"b","node":` + table(allOrders) + `}]}}}`, "takes no query", ctx},
		{"in a reaction's update", `{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"z","props":{"src":{"sql":{"scope":"user","query":"SELECT 1"}}}}]}}}`, "takes no query", ctx},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := f.surfaceCall(t, c.ctx, `{"op":"open","workspace":"shop","tree":`+screenOf(c.tree)+`}`)
			if !res.IsError || !strings.Contains(res.Text, c.want) {
				t.Errorf("got %q, want a refusal naming %q", res.Text, c.want)
			}
			if live, ok, err := f.surface.liveSurface(ctx, f.row(t, ctx, "shop")); err != nil || ok {
				t.Errorf("a refused open left a surface: %v %v", live.ID, err)
			}
		})
	}
}
