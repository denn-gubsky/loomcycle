package sqlmem

import (
	"context"
	"errors"
	"fmt"
)

// schema.go — RFC HN §3.1 GET …/schema: what tables a scope's agent plane
// holds, their columns and indexes, so an application can see at start whether
// the operator step that creates them has been done. Runtime-written catalog
// reads through QueryExisting: they never provision the scope or mark it used,
// so asking about a scope nobody has written leaves nothing behind.

// TableSchema is one table of a scope.
type TableSchema struct {
	Name    string
	Columns []ColumnSchema
	Indexes []IndexSchema
}

// ColumnSchema is one column: its declared type as the engine reports it
// (postgres: information_schema's data_type; sqlite: the declared type, "" when
// none was declared).
type ColumnSchema struct {
	Name       string
	Type       string
	NotNull    bool
	PrimaryKey bool
}

// IndexSchema is one index and the columns it covers, in index order. An
// expression's column is not listed.
type IndexSchema struct {
	Name    string
	Unique  bool
	Columns []string
}

// The catalog reads, per tier. Each returns one row per (table, column) or
// (table, index, column) so a scope's whole schema is two statements whatever
// its table count. SQLite's own tables (sqlite_*) are not the scope's and are
// left out.
const (
	sqliteSchemaColumns = `SELECT m.name, p.name, p.type, p."notnull", p.pk
FROM sqlite_schema AS m JOIN pragma_table_info(m.name) AS p
WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite\_%' ESCAPE '\'
ORDER BY m.name, p.cid`
	sqliteSchemaIndexes = `SELECT m.name, il.name, il."unique", ii.name
FROM sqlite_schema AS m JOIN pragma_index_list(m.name) AS il JOIN pragma_index_info(il.name) AS ii
WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite\_%' ESCAPE '\'
ORDER BY m.name, il.name, ii.seqno`

	pgSchemaColumns = `SELECT c.table_name, c.column_name, c.data_type, c.is_nullable = 'NO'
FROM information_schema.columns AS c
JOIN information_schema.tables AS t ON t.table_schema = c.table_schema AND t.table_name = c.table_name
WHERE c.table_schema = current_schema() AND t.table_type = 'BASE TABLE'
ORDER BY c.table_name, c.ordinal_position`
	pgSchemaIndexes = `SELECT t.relname, i.relname, ix.indisunique OR ix.indisprimary, a.attname, ix.indisprimary
FROM pg_catalog.pg_index AS ix
JOIN pg_catalog.pg_class AS t ON t.oid = ix.indrelid
JOIN pg_catalog.pg_class AS i ON i.oid = ix.indexrelid
JOIN pg_catalog.pg_namespace AS n ON n.oid = t.relnamespace
CROSS JOIN LATERAL unnest(ix.indkey) WITH ORDINALITY AS k(attnum, ord)
JOIN pg_catalog.pg_attribute AS a ON a.attrelid = t.oid AND a.attnum = k.attnum
WHERE n.nspname = current_schema() AND t.relkind = 'r'
ORDER BY t.relname, i.relname, k.ord`
)

// Schema returns the tables of the scope key names, by name. A scope that was
// never provisioned has none.
func (m *Manager) Schema(ctx context.Context, key ScopeKey) ([]TableSchema, error) {
	if err := key.validate(); err != nil {
		return nil, err
	}
	colSQL, idxSQL := sqliteSchemaColumns, sqliteSchemaIndexes
	if m.dialect == dialectPostgres {
		colSQL, idxSQL = pgSchemaColumns, pgSchemaIndexes
	}
	cols, err := m.QueryExisting(ctx, key, colSQL, nil)
	if errors.Is(err, ErrPlaneAbsent) {
		return []TableSchema{}, nil
	}
	if err != nil {
		return nil, err
	}
	idx, err := m.QueryExisting(ctx, key, idxSQL, nil)
	if errors.Is(err, ErrPlaneAbsent) {
		return []TableSchema{}, nil
	}
	if err != nil {
		return nil, err
	}
	if cols.Truncated || idx.Truncated {
		return nil, fmt.Errorf("sqlmem: the scope's schema is larger than one result holds (%d rows)", m.cfg.MaxRows)
	}

	var out []TableSchema
	at := map[string]int{}
	table := func(name string) *TableSchema {
		i, ok := at[name]
		if !ok {
			i = len(out)
			at[name] = i
			out = append(out, TableSchema{Name: name, Columns: []ColumnSchema{}, Indexes: []IndexSchema{}})
		}
		return &out[i]
	}
	pk := map[[2]string]bool{} // (table, column) in the primary key, postgres
	for _, r := range idx.Rows {
		if m.dialect == dialectPostgres && asBool(r[4]) {
			pk[[2]string{asString(r[0]), asString(r[3])}] = true
		}
	}
	for _, r := range cols.Rows {
		t := table(asString(r[0]))
		c := ColumnSchema{Name: asString(r[1]), Type: asString(r[2]), NotNull: asBool(r[3])}
		if m.dialect == dialectPostgres {
			c.PrimaryKey = pk[[2]string{t.Name, c.Name}]
		} else {
			c.PrimaryKey = asInt(r[4]) > 0
		}
		t.Columns = append(t.Columns, c)
	}
	for _, r := range idx.Rows {
		tname, iname := asString(r[0]), asString(r[1])
		if _, ok := at[tname]; !ok {
			continue // an index on something that is not one of the tables listed
		}
		t := table(tname)
		if n := len(t.Indexes); n > 0 && t.Indexes[n-1].Name == iname {
			t.Indexes[n-1].Columns = append(t.Indexes[n-1].Columns, asString(r[3]))
			continue
		}
		t.Indexes = append(t.Indexes, IndexSchema{Name: iname, Unique: asBool(r[2]), Columns: []string{asString(r[3])}})
	}
	if out == nil {
		out = []TableSchema{}
	}
	return out, nil
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

// asBool reads a catalog flag: a bool on postgres, an integer on sqlite.
func asBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case int64:
		return x != 0
	}
	return false
}

func asInt(v any) int64 {
	if x, ok := v.(int64); ok {
		return x
	}
	return 0
}
