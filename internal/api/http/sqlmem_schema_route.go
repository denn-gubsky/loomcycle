package http

import "net/http"

// GET /v1/_memory/sql/{scope}/schema (RFC HN §3.1, D8): the tables a scope
// holds, so an application can tell at start whether the operator step that
// creates them is done. Read-only, and it never provisions the scope.

type sqlColumnWire struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Nullable   bool   `json:"nullable"`
	PrimaryKey bool   `json:"primary_key"`
}

type sqlIndexWire struct {
	Name    string   `json:"name"`
	Unique  bool     `json:"unique"`
	Columns []string `json:"columns"`
}

type sqlTableWire struct {
	Name    string          `json:"name"`
	Columns []sqlColumnWire `json:"columns"`
	Indexes []sqlIndexWire  `json:"indexes"`
}

// handleSQLSchema serves GET /v1/_memory/sql/{scope}/schema.
func (s *Server) handleSQLSchema(w http.ResponseWriter, r *http.Request) {
	mem, ctx, scope, ok := s.sqlRouteEnter(w, r)
	if !ok {
		return
	}
	tables, f := mem.SQLSchema(ctx, scope)
	if f != nil {
		writeSQLFailure(w, f)
		return
	}
	out := make([]sqlTableWire, len(tables))
	for i, t := range tables {
		tw := sqlTableWire{Name: t.Name, Columns: make([]sqlColumnWire, len(t.Columns)), Indexes: make([]sqlIndexWire, len(t.Indexes))}
		for j, c := range t.Columns {
			tw.Columns[j] = sqlColumnWire{Name: c.Name, Type: c.Type, Nullable: !c.NotNull, PrimaryKey: c.PrimaryKey}
		}
		for j, ix := range t.Indexes {
			tw.Indexes[j] = sqlIndexWire{Name: ix.Name, Unique: ix.Unique, Columns: ix.Columns}
		}
		out[i] = tw
	}
	writeSQLReply(w, struct {
		Tables []sqlTableWire `json:"tables"`
	}{out})
}
