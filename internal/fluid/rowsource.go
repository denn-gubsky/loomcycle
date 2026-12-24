package fluid

import (
	"encoding/json"
	"strings"
	"time"
)

// Rows from SQL Memory (RFC IR §4.10). A table may take its rows from a
// read-only query: {"src": {"sql": {scope, query}}, "from": {"rows": "/path"}}.
// The Surface tool runs it with the run's authority when the tree arrives
// and writes the rows to the data model at from.rows. When it ran is written
// into src, so a later write that keeps the source does not run it again.

const (
	// MaxRowsQuery bounds a query's length.
	MaxRowsQuery = 8 << 10
	rowsReadKey  = "read_at"
	sourceSQL    = "sql"
)

// checkRowSources holds the tables' sources of a tree being written to their
// shape. A prepared reaction carries none: its gesture comes later, when no
// run is there to query, and rows written ahead would reach the page's data
// before the table shows. Like checkImages it never runs on a stored tree, and
// lets a src that is none be where the write leaves it as it was.
func checkRowSources(root *Node, old stored) error {
	var err error
	at := map[string]RowSource{}
	walk(root, nil, func(n, _ *Node) bool {
		raw, ok := n.Props["src"]
		if n.Type != TypeTable || !ok || isNull(raw) {
			return true
		}
		src, ok := parseRowSource(raw)
		if !ok && old.unchanged(n, "src") {
			return true
		}
		path := n.From["rows"]
		switch {
		case !ok:
			err = invalidf("node %q: a table's src must be {sql: {scope: agent, user or tenant, query}}, the query at most %d bytes", n.ID, MaxRowsQuery)
		case path == "":
			err = invalidf("node %q: a table with src needs from.rows, where its rows are written in the data", n.ID)
		case overlaps("/"+FeedsKey, path):
			err = invalidf("node %q: from.rows names the feeds' own data; pick another place for its rows", n.ID)
		}
		for other, held := range at {
			if err == nil && overlaps(other, path) && (other != path || held.sansTime() != src.sansTime()) {
				err = invalidf("node %q: another table's rows are written at %s; give each query its own place", n.ID, other)
			}
		}
		at[path] = src
		return err == nil
	})
	if err != nil {
		return err
	}
	drawn, queried := map[*Node]bool{}, map[string]bool{}
	walk(root, nil, func(n, _ *Node) bool {
		drawn[n] = true
		if _, ok := parseRowSource(n.Props["src"]); ok && n.Type == TypeTable {
			queried[n.ID] = true
		}
		return true
	})
	refuse := func(id string, raw json.RawMessage) {
		if _, ok := parseRowSource(raw); ok && err == nil {
			err = invalidf("node %q: a reaction's then takes no query; draw the table with the tree, or read the rows with from.rows", id)
		}
	}
	walkPrepared(Tree{Root: root}, func(n *Node) {
		if n.Type == TypeTable && !drawn[n] {
			raw := n.Props["src"]
			if _, ok := parseRowSource(raw); !ok && len(raw) > 0 && !isNull(raw) && !old.unchanged(n, "src") && err == nil {
				err = invalidf("node %q: a table a reaction puts takes no src; read its rows with from.rows", n.ID)
			}
			refuse(n.ID, raw)
		}
	}, func(op PatchOp) {
		refuse(op.ID, op.Props["src"])
		if _, moves := op.Props["from"]; moves && queried[op.ID] && err == nil {
			err = invalidf("node %q: a reaction's then may not change the from of a table a query fills: its rows would stay where they are", op.ID)
		}
	})
	return err
}

// RowSource is the query a table takes its rows from. ReadAt is when the
// core ran it, "" when it has not yet.
type RowSource struct {
	Scope  string
	Query  string
	ReadAt string
}

func (s RowSource) sansTime() RowSource { s.ReadAt = ""; return s }

func parseRowSource(raw json.RawMessage) (RowSource, bool) {
	var src struct {
		SQL    json.RawMessage `json:"sql"`
		ReadAt string          `json:"read_at"`
	}
	var q struct {
		Scope string `json:"scope"`
		Query string `json:"query"`
	}
	if !strictObject(raw, &src, sourceSQL, rowsReadKey) || !strictObject(src.SQL, &q, "scope", "query") ||
		!oneOf(q.Scope, sourceScopes...) || strings.TrimSpace(q.Query) == "" || len(q.Query) > MaxRowsQuery {
		return RowSource{}, false
	}
	if src.ReadAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, src.ReadAt); err != nil {
			return RowSource{}, false
		}
	}
	return RowSource{Scope: q.Scope, Query: q.Query, ReadAt: src.ReadAt}, true
}

// RowSite is a drawn table that takes its rows from a query.
type RowSite struct {
	Node   string
	Source RowSource
	// Path is where its rows go in the data model, Max how many it shows.
	Path string
	Max  int
	n    *Node
}

// SetReadAt writes when the query ran into the table's source, which it
// returns as it now is.
func (s RowSite) SetReadAt(at time.Time) (RowSource, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(s.n.Props["src"], &fields); err != nil {
		return RowSource{}, err
	}
	src := s.Source
	src.ReadAt = at.UTC().Format(time.RFC3339Nano)
	fields[rowsReadKey], _ = json.Marshal(src.ReadAt)
	raw, err := json.Marshal(fields)
	if err != nil {
		return RowSource{}, err
	}
	s.n.Props["src"] = raw
	return src, nil
}

// RowSites lists the drawn tables of t that take their rows from a query, in
// tree order.
func RowSites(t Tree) (out []RowSite) {
	if t.Root == nil {
		return nil
	}
	walk(t.Root, nil, func(n, _ *Node) bool {
		if n.Type != TypeTable || n.From["rows"] == "" {
			return true
		}
		if src, ok := parseRowSource(n.Props["src"]); ok {
			site := RowSite{Node: n.ID, Source: src, Path: n.From["rows"], Max: DefaultTableRows, n: n}
			_ = json.Unmarshal(n.Props["max_rows"], &site.Max)
			out = append(out, site)
		}
		return true
	})
	return out
}
