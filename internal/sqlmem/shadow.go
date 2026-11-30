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

// shadowReadFnRe matches a postgres function that runs SQL handed to it as text, or
// dumps a table it is given by name: the shadow cannot see into its argument.
var shadowReadFnRe = regexp.MustCompile(`(?i)(?:\b|")(?:query_to_xml(?:_and_xmlschema)?|query_to_xmlschema|` +
	`table_to_xml(?:_and_xmlschema)?|table_to_xmlschema|schema_to_xml(?:_and_xmlschema)?|schema_to_xmlschema|` +
	`database_to_xml(?:_and_xmlschema)?|database_to_xmlschema|cursor_to_xml|cursor_to_xmlschema|ts_stat|ts_rewrite)"?\s*\(`)

// shadowStatsRe matches the engines' column statistics, which hold sample values of
// the tables' columns (postgres pg_stats most_common_vals; sqlite_stat4 samples).
var shadowStatsRe = regexp.MustCompile(`(?i)(?:\b|")(?:pg_stats(?:_ext(?:_exprs)?)?|pg_statistic(?:_ext(?:_data)?)?|sqlite_stat[0-9])(?:\b|")`)

// shadowBypass refuses what would read past the shadow views.
func shadowBypass(statement string, views []ShadowView, d dialect) error {
	text := maskStringLiterals(stripComments(statement, d == dialectPostgres))
	if d == dialectPostgres && shadowReadFnRe.MatchString(text) {
		return refuse("a function that runs SQL given as text, or dumps a table by name, is not allowed in this read")
	}
	if shadowStatsRe.MatchString(text) {
		return refuse("the engine's column statistics are not readable in this read")
	}
	for _, v := range views {
		re := regexp.MustCompile(`(?i)\.\s*"?` + regexp.QuoteMeta(v.Name) + `"?(?:[^a-z0-9_$]|$)`)
		if re.MatchString(text) {
			return refuse("%s may only be named unqualified in this read", v.Name)
		}
	}
	return nil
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
	if err := shadowBypass(statement, views, m.dialect); err != nil {
		return nil, err
	}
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
