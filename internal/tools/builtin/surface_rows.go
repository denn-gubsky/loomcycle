package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// maxQueriesPerCommand bounds the queries one command runs for its tables.
const maxQueriesPerCommand = 8

// storeRows are the rows a command's queries read, on their way to the data
// model.
type storeRows struct {
	ops []fluid.DataOp
	// from is the source each op's rows were read from, with its read_at.
	from []fluid.RowSource
	// read says per table, for the agent, how many rows it got and whether
	// the query had more.
	read map[string]any
}

// readRows runs the queries the tables of next, the tree a command makes from
// cur, take their rows from (RFC IR §4.10). Rows cur already shows at that
// place are kept: the source has the time the core wrote, data, what the
// command leaves of the data model, still holds them, and the table asks for
// no more of them than before. Tables that share a place are read together.
func (s *Surface) readRows(ctx context.Context, cur, next fluid.Tree, data fluid.Data) (rows storeRows, refusal tools.Result, ok bool) {
	type place struct {
		src  fluid.RowSource
		path string
	}
	most := map[place]int{} // the rows read for each place cur shows
	for _, site := range fluid.RowSites(cur) {
		if site.Source.ReadAt != "" && data.Holds(site.Path) {
			at := place{site.Source, site.Path}
			most[at] = max(most[at], site.Max)
		}
	}
	sites := fluid.RowSites(next)
	want := map[string]int{} // rows to write per path to read
	for _, site := range sites {
		if had, ok := most[place{site.Source, site.Path}]; !ok || site.Max > had {
			want[site.Path] = 0
		}
	}
	if len(want) == 0 {
		return rows, tools.Result{}, true
	}
	for _, site := range sites {
		if n, ok := want[site.Path]; ok {
			want[site.Path] = max(n, site.Max)
		}
	}
	type answer struct {
		res *sqlmem.QueryResult
		at  time.Time
	}
	answers := map[fluid.RowSource]answer{}
	written := map[string]bool{}
	rows.read = map[string]any{}
	for _, site := range sites {
		most, stale := want[site.Path]
		if !stale {
			continue
		}
		src := site.Source
		src.ReadAt = ""
		a, done := answers[src]
		if !done {
			if len(answers) >= maxQueriesPerCommand {
				return rows, workspaceRefusal("rows_too_many", fmt.Sprintf("one command runs at most %d queries; send the rest in a later patch", maxQueriesPerCommand)), false
			}
			if a.res, refusal, ok = s.query(ctx, src); !ok {
				refusal.Text = fmt.Sprintf("node %q: %s", site.Node, refusal.Text)
				return rows, refusal, false
			}
			a.at = time.Now()
			answers[src] = a
		}
		read, err := site.SetReadAt(a.at)
		if err != nil {
			return rows, workspaceRefusal("invalid_tree", err.Error()), false
		}
		n := min(len(a.res.Rows), site.Max)
		rows.read[site.Node] = map[string]any{"count": n, "more": a.res.Truncated || len(a.res.Rows) > n}
		if written[site.Path] {
			continue
		}
		written[site.Path] = true
		value, err := rowObjects(a.res, min(len(a.res.Rows), most))
		op := fluid.DataOp{Op: "set", Path: site.Path, Value: value}
		if err == nil {
			// Alone in an empty model, so a value the data does not take is
			// refused with its table's name.
			_, err = fluid.ApplyDataOps(fluid.Data{}, []fluid.DataOp{op}, s.dataOptions(nil))
		}
		if err != nil {
			return rows, workspaceRefusal("rows_unreadable", fmt.Sprintf("node %q: %s", site.Node, err.Error())), false
		}
		rows.ops, rows.from = append(rows.ops, op), append(rows.from, read)
	}
	if err := fluid.CheckTree(next.Root, s.limits()); err != nil {
		return rows, workspaceRefusal("invalid_tree", err.Error()), false
	}
	return rows, tools.Result{}, true
}

// currentRows is r without the rows whose table the surface no longer shows as
// they were read: another command changed it between this one's tree and its
// data, and that one's rows are the ones to keep.
func (s *Surface) currentRows(ctx context.Context, row store.WorkspaceRow, id string, r storeRows) (storeRows, tools.Result, bool) {
	if len(r.ops) == 0 {
		return r, tools.Result{}, true
	}
	exp, live, err := s.liveSurface(ctx, row)
	if err != nil {
		return r, workspaceError(err, row.Name), false
	}
	if !live || exp.ID != id || exp.FluidTree == nil {
		return r, workspaceRefusal("not_found", fmt.Sprintf("workspace %q no longer shows the surface this write was made for", row.Name)), false
	}
	tree, err := fluid.ParseTree([]byte(*exp.FluidTree))
	if err != nil {
		return r, workspaceRefusal("internal", "the surface's stored tree is unreadable: "+err.Error()), false
	}
	out := storeRows{read: r.read}
	for i, op := range r.ops {
		if slices.ContainsFunc(fluid.RowSites(tree), func(site fluid.RowSite) bool { return site.Path == op.Path && site.Source == r.from[i] }) {
			out.ops, out.from = append(out.ops, op), append(out.from, r.from[i])
		}
	}
	return out, tools.Result{}, true
}

// query runs one read-only query as the Memory tool's sql_query runs it for
// this run: its grant, its hooks, the agent's sql_scopes, the validator and
// the audit.
func (s *Surface) query(ctx context.Context, src fluid.RowSource) (*sqlmem.QueryResult, tools.Result, bool) {
	const instead = "Write the rows with op=data"
	if tools.IsOffRunPlane(ctx) {
		return nil, errPermission("a table's query is not available outside a run", instead+"."), false
	}
	const tool = "Memory"
	if !slices.Contains(tools.PolicyOf(ctx).Tools, tool) {
		return nil, errPermission("a table's query needs the Memory tool, which this run does not have", instead+", or ask an operator to grant the tool."), false
	}
	in, _ := json.Marshal(map[string]any{"op": "sql_query", "scope": src.Scope, "statement": src.Query, "via": "Surface"})
	if res, refused := tools.AppNestedRefusal(ctx, tool, in); refused {
		return nil, res, false
	}
	if res, ok := tools.HookPreCheck(ctx, tool, in); !ok {
		return nil, classified("a table's query was refused by a Memory hook: "+res.Text, tools.CategoryPermission, false,
			instead+", or ask the operator about the hook."), false
	}
	if s.Memory == nil {
		return nil, workspaceRefusal("rows_unavailable", "SQL Memory is not available on this runtime"), false
	}
	res, f := s.Memory.SQLQuery(ctx, src.Scope, src.Query, nil)
	if f != nil {
		return nil, f.toolResult(), false
	}
	return res, tools.Result{}, true
}

// rowObjects is the first n rows of res as a table reads them: an array of
// objects keyed by the columns' names, their values as the SQL routes send
// them (SQLValueForWire).
func rowObjects(res *sqlmem.QueryResult, n int) (json.RawMessage, error) {
	for i, c := range res.Columns {
		if slices.ContainsFunc(res.Columns[:i], func(other string) bool { return fluid.SameKey(other, c) }) {
			return nil, fmt.Errorf("the query returns two columns named %q (case does not count); name them apart with AS", c)
		}
	}
	out := make([]map[string]any, n)
	for i := range out {
		row := make(map[string]any, len(res.Columns))
		for j, c := range res.Columns {
			typ := ""
			if j < len(res.ColumnTypes) {
				typ = res.ColumnTypes[j]
			}
			row[c] = SQLValueForWire(res.Rows[i][j], typ)
		}
		out[i] = row
	}
	return json.Marshal(out)
}

// into is d with the rows in it.
func (r storeRows) into(d fluid.Data, opt fluid.DataOptions) (fluid.Data, tools.Result, bool) {
	if len(r.ops) == 0 {
		return d, tools.Result{}, true
	}
	next, err := fluid.ApplyDataOps(d, r.ops, opt)
	if err != nil {
		return fluid.Data{}, dataRefusal(err), false
	}
	return next, tools.Result{}, true
}

// nextData is the data model a command that sends values, reads rows or does
// both makes of cur.
func (s *Surface) nextData(cur fluid.Data, values json.RawMessage, rows storeRows) (fluid.Data, tools.Result, bool) {
	if len(values) > 0 {
		d, refusal, ok := s.newData(values, cur.Rev)
		if !ok {
			return d, refusal, false
		}
		cur = d
	}
	d, refusal, ok := rows.into(cur, s.dataOptions(nil))
	if ok && len(values) > 0 && len(rows.ops) > 0 {
		d.Rev = cur.Rev // one write, one revision
	}
	return d, refusal, ok
}

// checkRowsFit refuses, before the tree is written, rows the surface's data
// has no room or place for.
func (s *Surface) checkRowsFit(exp store.WorkspaceExposure, values json.RawMessage, rows storeRows) (tools.Result, bool) {
	cur, refusal, ok := readData(exp)
	if !ok {
		return refusal, false
	}
	_, refusal, ok = s.nextData(cur, values, rows)
	return refusal, ok
}
