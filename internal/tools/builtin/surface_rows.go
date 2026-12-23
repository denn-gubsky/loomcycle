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
	// read says per table, for the agent, how many rows it got and whether
	// the query had more.
	read map[string]any
}

// readRows runs the queries the tables of next, the tree a command makes from
// cur, take their rows from (RFC IR §4.10). One cur already holds, with the
// time the core wrote, is not run again, unless the command replaces the data
// the rows are in (replaced).
func (s *Surface) readRows(ctx context.Context, cur, next fluid.Tree, replaced bool) (rows storeRows, refusal tools.Result, ok bool) {
	type held struct {
		src  fluid.RowSource
		path string
	}
	shown := map[held]bool{}
	for _, site := range fluid.RowSites(cur) {
		shown[held{site.Source, site.Path}] = site.Source.ReadAt != "" && !replaced
	}
	type answer struct {
		res *sqlmem.QueryResult
		at  time.Time
	}
	answers := map[fluid.RowSource]answer{}
	most := map[string]int{} // rows written per path: two tables may share one
	for _, site := range fluid.RowSites(next) {
		if shown[held{site.Source, site.Path}] {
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
				return rows, refusal, false
			}
			a.at = time.Now()
			answers[src] = a
		}
		n := min(len(a.res.Rows), site.Max)
		if err := site.SetReadAt(a.at); err != nil {
			return rows, workspaceRefusal("invalid_tree", err.Error()), false
		}
		if rows.read == nil {
			rows.read = map[string]any{}
		}
		rows.read[site.Node] = map[string]any{"count": n, "more": a.res.Truncated || len(a.res.Rows) > n}
		if had, wrote := most[site.Path]; wrote && had >= n {
			continue
		}
		most[site.Path] = n
		value, err := rowObjects(a.res, n)
		if err != nil {
			return rows, workspaceRefusal("rows_unreadable", fmt.Sprintf("node %q: %s", site.Node, err.Error())), false
		}
		rows.ops = append(rows.ops, fluid.DataOp{Op: "set", Path: site.Path, Value: value})
	}
	if len(rows.ops) > 0 {
		if err := fluid.Validate(next.Root, s.limits()); err != nil {
			return rows, workspaceRefusal("invalid_tree", err.Error()), false
		}
	}
	return rows, tools.Result{}, true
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
	seen := map[string]bool{}
	for _, c := range res.Columns {
		if seen[c] {
			return nil, fmt.Errorf("the query returns two columns named %q; name them apart with AS", c)
		}
		seen[c] = true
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
