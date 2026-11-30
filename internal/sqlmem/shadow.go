package sqlmem

// shadow.go — running an agent's read with some of a plane's tables shadowed by
// temporary views (RFC GQ P7.2). The caller names, per table, the rows the statement
// may see; the backend creates a TEMP VIEW of that name over the real table, inside
// one transaction on one connection, runs the statement and rolls back. An
// unqualified table name resolves to the temp schema first on both tiers (sqlite
// searches temp before main; postgres searches pg_temp before the role's
// search_path for relations), so the statement reads the view, and the rows left out
// are physically absent from what it can reach.
//
// What could read past a shadow is refused first (shadowBypass): a schema-qualified
// name of a shadowed table, the engine's statistics tables (sample values), and on
// postgres the functions that run SQL given as text (query_to_xml and its family,
// ts_stat, ts_rewrite), whose argument no name check can see into.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ShadowView replaces table Name, for one statement, by a view of it.
type ShadowView struct {
	// Name is the table shadowed: a plain identifier of the plane.
	Name string
	// Select is the view's query. base qualifies a real table of the plane (this
	// one or another), so the view never reads itself or another shadow.
	Select func(base func(table string) string) string
}

// shadowQuerier is a backend that can run a read under shadow views. An optional
// interface, so a backend without it is refused rather than read unshadowed.
type shadowQuerier interface {
	queryShadowed(ctx context.Context, key ScopeKey, statement string, maxBytes int, views []ShadowView) (*QueryResult, error)
}

// shadowNameRe: a shadowed name is a plain identifier, interpolated into DDL.
var shadowNameRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// shadowReadFns are the postgres functions that run SQL handed to them as text, or
// dump a table given by name: no view can stand in for what their argument names.
var shadowReadFns = map[string]bool{
	"query_to_xml": true, "query_to_xml_and_xmlschema": true, "query_to_xmlschema": true,
	"table_to_xml": true, "table_to_xml_and_xmlschema": true, "table_to_xmlschema": true,
	"schema_to_xml": true, "schema_to_xml_and_xmlschema": true, "schema_to_xmlschema": true,
	"database_to_xml": true, "database_to_xml_and_xmlschema": true, "database_to_xmlschema": true,
	"cursor_to_xml": true, "cursor_to_xmlschema": true, "ts_stat": true, "ts_rewrite": true,
}

// shadowStatsRe matches postgres's column statistics, which hold sample values of the
// tables' columns (pg_stats most_common_vals). sqlite's are engine tables.
var shadowStatsRe = regexp.MustCompile(`^(?:pg_stats(?:_ext(?:_exprs)?)?|pg_statistic(?:_ext(?:_data)?)?)$`)

// sqliteEngineTables reach a scope's file beneath its tables, where no table name
// appears: sqlite_dbpage reads (and, without defensive mode, writes) raw pages, every
// table's text included; dbstat reports every table's pages; the schema catalogs hold
// every table's definition (and, during a shadowed read, the views' withheld ids).
var sqliteEngineTables = map[string]bool{
	"sqlite_dbpage": true, "sqlite_dbstat": true, "dbstat": true,
	"sqlite_schema": true, "sqlite_master": true, "sqlite_temp_schema": true, "sqlite_temp_master": true,
}

// IsEngineTable reports a sqlite engine table or table-valued function, by its
// lower-cased name: sqliteEngineTables, the statistics tables (sqlite_stat*, sample
// values of indexed columns) and the pragma_* functions (engine state and every
// table's shape). The one list: the Memory tool's SQL guard and the Document plane's
// shadowed raw reads both refuse these. On postgres no such table exists, so refusing
// the names there costs nothing.
func IsEngineTable(name string) bool {
	return sqliteEngineTables[name] || strings.HasPrefix(name, "sqlite_stat") || strings.HasPrefix(name, "pragma_")
}

// shadowBypass refuses what would read past the shadow views. It reads the statement
// as tokens — the dialect's own tokenizer, so every quoting form ("x", [x], `x`, and on
// sqlite a 'x' string used as a name) and every comment is read as the engine reads
// it — and refuses:
//
//   - any qualified name X.Y whose qualifier X is a schema of the plane (sqlite main
//     and temp; postgres the scope's schema and pg_temp*) or whose name Y is a shadowed
//     table: the real table would be read instead of its view;
//   - the engines' column statistics, which hold sample values of the columns;
//   - on postgres, the functions that run SQL given as text (shadowReadFns).
//
// An alias's column (c.title) is neither, and passes. A statement postgres's tokenizer
// cannot read plainly is refused.
//
// It returns the shadowed tables the statement names: with qualification and the
// SQL-from-text functions refused, a statement reads only tables it names, so only
// their views need creating.
func shadowBypass(statement string, views []ShadowView, d dialect, schemas []string) (map[string]bool, error) {
	var toks []widthToken
	if d == dialectPostgres {
		var err error
		if toks, err = pgTokens(statement, false); err != nil {
			return nil, err
		}
	} else {
		toks = widthTokens(stripComments(statement, false), false)
	}
	norm := func(t widthToken) string {
		if d == dialectPostgres && t.quoted {
			return t.text // a quoted postgres name is case-sensitive
		}
		return strings.ToLower(t.text)
	}
	name := func(t widthToken) bool {
		// sqlite takes a '…' string where a name is expected.
		return t.kind == tokIdent || d != dialectPostgres && t.kind == tokString
	}
	shadowed := map[string]bool{}
	for _, v := range views {
		shadowed[v.Name] = true
	}
	schema := map[string]bool{}
	for _, s := range schemas {
		schema[s] = true
	}
	named := map[string]bool{}
	for i, t := range toks {
		if name(t) {
			n := norm(t)
			if shadowStatsRe.MatchString(n) {
				return nil, refuse("the engine's column statistics are not readable in this read")
			}
			// Names read case-folded even when quoted: sqlite's names are not
			// case-sensitive, and a quoted postgres name of this spelling names nothing.
			if IsEngineTable(strings.ToLower(t.text)) {
				return nil, refuse("%s reads the database file beneath its tables (pages, statistics, the schema catalog); it is not readable in this read", strings.ToLower(t.text))
			}
			if d == dialectPostgres && shadowReadFns[n] {
				return nil, refuse("%s runs SQL given as text, or dumps a table by name; it is not allowed in this read", n)
			}
			if shadowed[n] {
				named[n] = true
			}
		}
		if t.kind != tokPunct || t.text != "." || i == 0 || i+1 >= len(toks) || !name(toks[i-1]) || !name(toks[i+1]) {
			continue
		}
		x, y := norm(toks[i-1]), norm(toks[i+1])
		if schema[x] || strings.HasPrefix(x, "pg_temp") || shadowed[y] {
			return nil, refuse("a table may only be named unqualified in this read (%s.%s)", x, y)
		}
	}
	return named, nil
}

// QueryCappedShadowed is QueryCapped with each named table shadowed by its view for
// this statement only. No views: QueryCapped exactly.
func (m *Manager) QueryCappedShadowed(ctx context.Context, key ScopeKey, statement string, views []ShadowView) (*QueryResult, error) {
	if len(views) == 0 {
		return m.QueryCapped(ctx, key, statement, nil)
	}
	if err := m.lexAgentStatement(statement); err != nil {
		return nil, err
	}
	if err := validateStatementForDialect(statement, true, m.dialect); err != nil {
		return nil, err
	}
	if err := validateWidths(statement, m.dialect, valueLengthLimit(m.cfg)); err != nil {
		return nil, err
	}
	if err := key.validate(); err != nil {
		return nil, err
	}
	for _, v := range views {
		if !shadowNameRe.MatchString(v.Name) || v.Select == nil {
			return nil, fmt.Errorf("sqlmem: shadow view %q is not a plain table name with a query", v.Name)
		}
	}
	schemas := []string{"main", "temp"}
	if m.dialect == dialectPostgres {
		schema, _, err := pgScopeNames(m.onPlane(key))
		if err != nil {
			return nil, err
		}
		schemas = []string{schema}
	}
	named, err := shadowBypass(statement, views, m.dialect, schemas)
	if err != nil {
		return nil, err
	}
	used := make([]ShadowView, 0, len(named))
	for _, v := range views {
		if named[v.Name] {
			used = append(used, v)
		}
	}
	views = used
	sq, ok := m.backend.(shadowQuerier)
	if !ok {
		return nil, errors.New("sqlmem: this backend cannot shadow a table for a read")
	}
	defer m.touch(key)
	if m.dialect == dialectPostgres {
		if err := pgCheckWrappable(statement); err != nil {
			return nil, err
		}
		limit := valueLengthLimit(m.cfg)
		res, err := sq.queryShadowed(ctx, m.onPlane(key), wrapValueLimit(statement, limit), m.cfg.MaxResultBytes, views)
		return res, cappedErr(err, limit)
	}
	return sq.queryShadowed(ctx, m.onPlane(key), statement, m.cfg.MaxResultBytes, views)
}

// createShadows creates each view in tx.
func createShadows(ctx context.Context, tx *sql.Tx, views []ShadowView, quote func(string) string, base func(string) string) error {
	for _, v := range views {
		if _, err := tx.ExecContext(ctx, "CREATE TEMP VIEW "+quote(v.Name)+" AS "+v.Select(base)); err != nil {
			return fmt.Errorf("sqlmem: shadow %s: %w", v.Name, err)
		}
	}
	return nil
}

// queryShadowed (sqlite): one transaction on the scope file's one connection, rolled
// back, so the temp views exist for this statement only and never for the next
// caller of the connection.
func (b *sqliteBackend) queryShadowed(ctx context.Context, key ScopeKey, statement string, maxBytes int, views []ShadowView) (*QueryResult, error) {
	path, err := key.keyPath(b.cfg.Root)
	if err != nil {
		return nil, err
	}
	db, err := b.acquire(path)
	if err != nil {
		return nil, err
	}
	defer b.release(path)

	qctx, cancel := withTimeout(b.cfg, ctx)
	defer cancel()
	conn, done, err := b.opConn(qctx, db, maxBytes > 0)
	if err != nil {
		return nil, err
	}
	defer done()
	tx, err := conn.BeginTx(qctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := createShadows(qctx, tx, views, quoteIdent, func(t string) string { return "main." + quoteIdent(t) }); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(qctx, statement)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectRows(rows, b.cfg.MaxRows, maxBytes)
}

// queryShadowed (postgres): the views need a writable transaction, so the
// transaction starts writable, creates them, and is made READ ONLY before the
// statement runs — the same write backstop readScope gives, for the agent's SQL.
// Rolled back, which drops the views.
func (b *postgresBackend) queryShadowed(ctx context.Context, key ScopeKey, statement string, maxBytes int, views []ShadowView) (*QueryResult, error) {
	schema, role, err := pgScopeNames(key)
	if err != nil {
		return nil, err
	}
	if err := b.provision(ctx, schema, role, key); err != nil {
		return nil, err
	}
	sc, err := b.acquireScope(role)
	if err != nil {
		return nil, err
	}
	defer b.releaseScope(sc)

	qctx, cancel := withTimeout(b.cfg, ctx)
	defer cancel()
	conn, done, err := b.agentConn(qctx, sc.db, maxBytes > 0)
	if err != nil {
		return nil, b.healAuth(schema, role, err)
	}
	defer done()
	tx, err := conn.BeginTx(qctx, nil)
	if err != nil {
		return nil, b.healAuth(schema, role, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := createShadows(qctx, tx, views, q, func(t string) string { return q(schema) + "." + q(t) }); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(qctx, "SET LOCAL transaction_read_only = on"); err != nil {
		return nil, fmt.Errorf("sqlmem: make the shadowed read read-only: %w", err)
	}
	rows, err := tx.QueryContext(qctx, statement)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectRows(rows, b.cfg.MaxRows, maxBytes)
}
