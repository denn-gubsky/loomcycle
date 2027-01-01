package sqlmem

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// dump_postgres.go — the postgres tier of the snapshot dump seam (RFC AA Phase
// 3e). listScopes reads the identity registry; export reconstructs a logical
// dump (a mini pg_dump from the catalog) running as the SCOPE ROLE; restore
// replays it as the scope role through the normal provisioned path.
//
// Fidelity scope: tables (columns with type/DEFAULT/NOT NULL/generated-stored),
// enum types, owned sequences (serial round-trips: CREATE SEQUENCE + nextval
// default + setval; custom increment/min/max are NOT preserved),
// PK/UNIQUE/CHECK/exclusion + standalone indexes, and FOREIGN KEY constraints
// (applied after data). Data is read column-by-column as ::text and re-inserted
// with per-column ::type casts — the one universal text↔type bridge that handles
// vector / jsonb / timestamptz / numeric uniformly.
//
// Not carried: views, triggers, functions, rules, row security, other
// user-defined types, inheritance and identity (columns and rows are). A
// partitioned table is carried as ONE plain table of the same name holding every
// partition's rows; the partitions are not carried on their own, which would
// restore each row twice. pgLeftOut counts all of these per scope into
// ScopeDump.LeftOut, so the capture and each restore can say so. Custom sequence
// parameters are lost without a word.

// listScopes reads the durable scopes from the identity registry, skipping any
// whose schema has since been dropped (a dangling row that a missed cleanup
// left) by joining against information_schema.schemata, and any still under
// the names version not in force (a scope the name migration skipped: it
// cannot be read under this version's names, RFC HY §3).
//
// A tenant limits the rows to it ("" lists every tenant).
func (b *postgresBackend) listScopes(ctx context.Context, tenant string) ([]ScopeKey, error) {
	rows, err := b.admin.QueryContext(ctx,
		`SELECT r.tenant, r.scope, r.scope_id
		   FROM sqlmem_meta.scope_registry r
		   JOIN information_schema.schemata s ON s.schema_name = r.schema_name
		  WHERE r.scope <> $1 AND ($2 = '' OR r.tenant = $2)
		    AND left(r.schema_name, length($3)) = $3
		  ORDER BY r.schema_name`, runScope, tenant, b.names.prefixes().agentSchema)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: list scopes: %w", err)
	}
	defer rows.Close()
	var out []ScopeKey
	for rows.Next() {
		var k ScopeKey
		if err := rows.Scan(&k.Tenant, &k.Scope, &k.ScopeID); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// scopeExists looks the scope's schema up in the catalog; it never provisions
// the schema or its role. pg_namespace, not information_schema.schemata, which
// lists only the schemas the current role has privileges on.
//
// A scope exists when either plane does; a doc-plane key asks about that plane
// alone.
func (b *postgresBackend) scopeExists(ctx context.Context, key ScopeKey) (bool, error) {
	schema, _, err := b.names.names(key)
	if err != nil {
		return false, err
	}
	other := schema
	if !key.isDoc() {
		if ds, _, ok := pgDocPair(schema); ok {
			other = ds
		}
	}
	var ok bool
	if err := b.admin.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname IN ($1, $2))`, schema, other).Scan(&ok); err != nil {
		return false, fmt.Errorf("sqlmem: scope exists: %w", err)
	}
	return ok, nil
}

// refuseMissing makes provision's refusals of a doc plane and its agent plane.
func (b *postgresBackend) refuseMissing(ctx context.Context, key ScopeKey) error {
	if err := b.checkNames(); err != nil {
		return err
	}
	for _, k := range []ScopeKey{key.wholeScope(), key} {
		schema, _, err := b.names.names(k)
		if err != nil {
			return err
		}
		if err := b.refuseUnmigrated(ctx, schema, k); err != nil {
			return err
		}
	}
	return nil
}

// planeInUse answers from the provisioning memo, which a drop clears.
func (b *postgresBackend) planeInUse(key ScopeKey) bool {
	schema, _, err := b.names.names(key)
	if err != nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.provisioned[schema]
}

// exportScope reconstructs the scope's schema DDL + data from the catalog,
// running as the scope role inside a read-only transaction for a consistent view.
func (b *postgresBackend) exportScope(ctx context.Context, key ScopeKey) (*ScopeDump, error) {
	schema, role, err := b.names.names(key)
	if err != nil {
		return nil, err
	}
	if err := b.provision(ctx, schema, role, key); err != nil {
		return nil, err
	}
	sc, err := b.acquireScope(ctx, key.Tenant, role)
	if err != nil {
		return nil, err
	}
	defer b.releaseScopeClosed(sc)

	tx, err := sc.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, b.healAuth(schema, role, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, pgStatementTimeout(exportScopeTimeout)); err != nil {
		return nil, err
	}

	dump := &ScopeDump{}
	if dump.LeftOut, err = pgLeftOut(ctx, tx, schema); err != nil {
		return nil, err
	}

	// Enum types first (a column may reference one).
	enumDDL, err := pgEnumDDL(ctx, tx, schema)
	if err != nil {
		return nil, err
	}
	dump.DDL = append(dump.DDL, enumDDL...)

	// Sequences next (a serial column's DEFAULT references them).
	seqDDL, err := pgSequenceDDL(ctx, tx, schema)
	if err != nil {
		return nil, err
	}
	dump.DDL = append(dump.DDL, seqDDL...)

	tables, err := pgTableNames(ctx, tx, schema)
	if err != nil {
		return nil, err
	}
	var constraintDDL, fkDDL, indexDDL []string
	for _, t := range tables {
		createDDL, td, err := pgExportTable(ctx, tx, schema, t)
		if err != nil {
			return nil, err
		}
		dump.DDL = append(dump.DDL, createDDL) // CREATE TABLE before constraints/indexes
		dump.Tables = append(dump.Tables, *td)

		cons, fks, err := pgConstraintDDL(ctx, tx, schema, t)
		if err != nil {
			return nil, err
		}
		constraintDDL = append(constraintDDL, cons...)
		fkDDL = append(fkDDL, fks...)

		idx, err := pgIndexDDL(ctx, tx, schema, t)
		if err != nil {
			return nil, err
		}
		indexDDL = append(indexDDL, idx...)
	}
	// All tables exist before their (non-FK) constraints + indexes; FKs go last.
	dump.DDL = append(dump.DDL, constraintDDL...)
	dump.DDL = append(dump.DDL, indexDDL...)
	dump.PostDDL = fkDDL
	return dump, nil
}

// pgEnumDDL reconstructs CREATE TYPE … AS ENUM for the scope's own enum types,
// emitted before tables so an enum column resolves on restore. Enums are the
// common agent-created custom type; other user-defined kinds (domains,
// functions, aggregates, operators, composite types) are NOT captured (pgLeftOut
// counts them); a table that needs one fails its scope's restore.
// Re-restore re-runs CREATE TYPE → 42710, tolerated by isAlreadyExists.
func pgEnumDDL(ctx context.Context, tx *sql.Tx, schema string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT t.typname, e.enumlabel
		   FROM pg_catalog.pg_type t
		   JOIN pg_catalog.pg_namespace n ON n.oid = t.typnamespace
		   JOIN pg_catalog.pg_enum e ON e.enumtypid = t.oid
		  WHERE n.nspname = $1 AND t.typtype = 'e'
		  ORDER BY t.typname, e.enumsortorder`, schema)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: read enum types: %w", err)
	}
	defer rows.Close()
	var order []string
	labels := map[string][]string{}
	for rows.Next() {
		var name, label string
		if err := rows.Scan(&name, &label); err != nil {
			return nil, err
		}
		if _, ok := labels[name]; !ok {
			order = append(order, name)
		}
		labels[name] = append(labels[name], lit(label)) // enum labels are agent text → quoted
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	for _, name := range order {
		out = append(out, fmt.Sprintf(`CREATE TYPE %s.%s AS ENUM (%s)`,
			q(schema), q(name), strings.Join(labels[name], ", ")))
	}
	return out, nil
}

// pgSequenceDDL emits CREATE SEQUENCE IF NOT EXISTS + a setval to restore each
// owned sequence's current position (serial counters survive the round-trip).
func pgSequenceDDL(ctx context.Context, tx *sql.Tx, schema string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT c.relname FROM pg_catalog.pg_class c
		   JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = $1 AND c.relkind = 'S' ORDER BY c.relname`, schema)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: read sequences: %w", err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	for _, n := range names {
		qualified := q(schema) + "." + q(n)
		out = append(out, fmt.Sprintf(`CREATE SEQUENCE IF NOT EXISTS %s`, qualified))
		var last int64
		var called bool
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT last_value, is_called FROM %s`, qualified)).Scan(&last, &called); err != nil {
			return nil, fmt.Errorf("sqlmem: read sequence %q: %w", n, err)
		}
		// setval's regclass arg is the quoted qualified name as a string literal
		// (regclass parses the embedded double-quotes, so a sequence whose name
		// has uppercase/special chars still resolves).
		out = append(out, fmt.Sprintf(`SELECT pg_catalog.setval(%s, %d, %t)`, lit(qualified), last, called))
	}
	return out, nil
}

// pgLeftOut counts what the schema holds that a dump does not carry, in words.
func pgLeftOut(ctx context.Context, tx *sql.Tx, schema string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH ns AS (SELECT oid FROM pg_catalog.pg_namespace WHERE nspname = $1),
		     rel AS (SELECT c.* FROM pg_catalog.pg_class c JOIN ns ON ns.oid = c.relnamespace)
		SELECT what, n FROM (
		  SELECT 1 AS o, 'view(s)' AS what, count(*) AS n FROM rel WHERE relkind = 'v'
		  UNION ALL SELECT 2, 'materialized view(s)', count(*) FROM rel WHERE relkind = 'm'
		  UNION ALL SELECT 3, 'trigger(s)', count(*) FROM pg_catalog.pg_trigger t JOIN rel ON rel.oid = t.tgrelid
		             WHERE NOT t.tgisinternal AND t.tgparentid = 0
		  UNION ALL SELECT 4, 'function(s) or procedure(s)', count(*) FROM pg_catalog.pg_proc p JOIN ns ON ns.oid = p.pronamespace
		  UNION ALL SELECT 5, 'rule(s)', count(*) FROM pg_catalog.pg_rewrite r JOIN rel ON rel.oid = r.ev_class WHERE r.rulename <> '_RETURN'
		  UNION ALL SELECT 6, 'row security policy(ies)', count(*) FROM pg_catalog.pg_policy p JOIN rel ON rel.oid = p.polrelid
		  UNION ALL SELECT 7, 'user-defined type(s) other than enums', count(*) FROM pg_catalog.pg_type t JOIN ns ON ns.oid = t.typnamespace
		             LEFT JOIN pg_catalog.pg_class tc ON tc.oid = t.typrelid
		             WHERE t.typtype IN ('d','r') OR (t.typtype = 'c' AND tc.relkind = 'c')
		  UNION ALL SELECT 8, 'partitioned table(s), whose rows are carried as one plain table each', count(*) FROM rel WHERE relkind = 'p' AND NOT relispartition
		  UNION ALL SELECT 9, 'inheritance link(s) between tables', count(*) FROM pg_catalog.pg_inherits i JOIN rel ON rel.oid = i.inhrelid
		             WHERE rel.relkind = 'r' AND NOT rel.relispartition
		  UNION ALL SELECT 10, 'identity setting(s) of columns, whose values are carried', count(*) FROM pg_catalog.pg_attribute a JOIN rel ON rel.oid = a.attrelid
		             WHERE a.attidentity <> '' AND NOT a.attisdropped AND rel.relkind IN ('r','p') AND NOT rel.relispartition
		  UNION ALL SELECT 11, 'table(s) with row security in force, whose hidden rows are missing', count(*) FROM rel
		             WHERE relkind IN ('r','p') AND NOT relispartition AND pg_catalog.row_security_active(oid)
		) x WHERE n > 0 ORDER BY o`, schema)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: count what the dump leaves out: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var what string
		var n int64
		if err := rows.Scan(&what, &n); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("%d %s", n, what))
	}
	return out, rows.Err()
}

// pgTableNames lists the schema's ordinary and partitioned tables, but not the
// partitions: a partitioned table's own SELECT returns their rows.
func pgTableNames(ctx context.Context, tx *sql.Tx, schema string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT c.relname FROM pg_catalog.pg_class c
		   JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = $1 AND c.relkind IN ('r','p') AND NOT c.relispartition ORDER BY c.relname`, schema)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: read table list: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// pgExportTable reconstructs CREATE TABLE from pg_attribute + reads the data
// (every column as ::text). Generated-stored columns are kept in the DDL but
// excluded from the data (they can't be inserted).
func pgExportTable(ctx context.Context, tx *sql.Tx, schema, table string) (string, *TableDump, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT a.attname,
		        pg_catalog.format_type(a.atttypid, a.atttypmod) AS coltype,
		        a.attnotnull,
		        a.attgenerated,
		        a.atthasdef,
		        pg_catalog.pg_get_expr(ad.adbin, ad.adrelid) AS coldefault
		   FROM pg_catalog.pg_attribute a
		   JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
		   JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		   LEFT JOIN pg_catalog.pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		  WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped
		  ORDER BY a.attnum`, schema, table)
	if err != nil {
		return "", nil, fmt.Errorf("sqlmem: read columns of %q: %w", table, err)
	}
	var defs []string
	td := &TableDump{Name: table}
	for rows.Next() {
		var name, coltype, generated string
		var notnull, hasdef bool
		var coldefault sql.NullString
		if err := rows.Scan(&name, &coltype, &notnull, &generated, &hasdef, &coldefault); err != nil {
			rows.Close()
			return "", nil, err
		}
		def := q(name) + " " + coltype
		switch {
		case generated == "s": // STORED generated column — keep the expression
			def += " GENERATED ALWAYS AS (" + coldefault.String + ") STORED"
		case generated == "v": // the same, VIRTUAL (postgres 18)
			def += " GENERATED ALWAYS AS (" + coldefault.String + ") VIRTUAL"
		case hasdef && coldefault.Valid && coldefault.String != "":
			def += " DEFAULT " + coldefault.String
		}
		if notnull {
			def += " NOT NULL"
		}
		defs = append(defs, def)
		if generated == "" { // generated columns are not insertable
			td.Columns = append(td.Columns, name)
			td.ColumnTypes = append(td.ColumnTypes, coltype)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	createDDL := fmt.Sprintf("CREATE TABLE %s.%s (\n  %s\n)", q(schema), q(table), strings.Join(defs, ",\n  "))

	if err := pgReadTableData(ctx, tx, schema, td); err != nil {
		return "", nil, err
	}
	return createDDL, td, nil
}

// pgReadTableData fills td.Rows by selecting every (insertable) column as ::text,
// so each value is a string or nil regardless of its postgres type.
func pgReadTableData(ctx context.Context, tx *sql.Tx, schema string, td *TableDump) error {
	if len(td.Columns) == 0 {
		return nil
	}
	sel := make([]string, len(td.Columns))
	for i, c := range td.Columns {
		sel[i] = q(c) + "::text"
	}
	from, err := pgOwnRows(ctx, tx, schema, td.Name)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+strings.Join(sel, ", ")+from)
	if err != nil {
		return fmt.Errorf("sqlmem: read data of %q: %w", td.Name, err)
	}
	defer rows.Close()
	for rows.Next() {
		cells := make([]sql.NullString, len(td.Columns))
		ptrs := make([]any, len(td.Columns))
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		row := make([]any, len(cells))
		for i, c := range cells {
			if c.Valid {
				row[i] = c.String
			} else {
				row[i] = nil
			}
		}
		td.Rows = append(td.Rows, row)
	}
	return rows.Err()
}

// pgOwnRows is the FROM clause for a table's own rows: a table others inherit from
// would return theirs as well, which are dumped with them. A partitioned table has
// none of its own, and its partitions are not dumped, so it is read whole.
func pgOwnRows(ctx context.Context, tx *sql.Tx, schema, table string) (string, error) {
	var parted bool
	if err := tx.QueryRowContext(ctx,
		`SELECT c.relkind = 'p' FROM pg_catalog.pg_class c
		   JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = $1 AND c.relname = $2`, schema, table).Scan(&parted); err != nil {
		return "", fmt.Errorf("sqlmem: check what %q is: %w", table, err)
	}
	only := "ONLY "
	if parted {
		only = ""
	}
	return ` FROM ` + only + q(schema) + `.` + q(table), nil
}

// pgConstraintDDL returns the non-FK constraints (PK/UNIQUE/CHECK/exclusion) and
// the FK constraints separately — FKs are applied after data so insert order is
// irrelevant. pg_get_constraintdef yields a safely-quoted definition.
func pgConstraintDDL(ctx context.Context, tx *sql.Tx, schema, table string) (nonFK, fk []string, err error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT con.conname, con.contype, pg_catalog.pg_get_constraintdef(con.oid, true) AS def
		   FROM pg_catalog.pg_constraint con
		   JOIN pg_catalog.pg_class c ON c.oid = con.conrelid
		   JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = $1 AND c.relname = $2 AND con.contype IN ('p','u','c','x','f')
		    AND con.conparentid = 0 -- a foreign key to a partitioned table has a row per partition too
		  ORDER BY con.contype, con.conname`, schema, table)
	if err != nil {
		return nil, nil, fmt.Errorf("sqlmem: read constraints of %q: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, ctype, def string
		if err := rows.Scan(&name, &ctype, &def); err != nil {
			return nil, nil, err
		}
		stmt := fmt.Sprintf("ALTER TABLE %s.%s ADD CONSTRAINT %s %s", q(schema), q(table), q(name), def)
		if ctype == "f" {
			fk = append(fk, stmt)
		} else {
			nonFK = append(nonFK, stmt)
		}
	}
	return nonFK, fk, rows.Err()
}

// pgIndexDDL returns the standalone indexes (those NOT backing a constraint —
// PK/UNIQUE indexes are recreated by their ADD CONSTRAINT). pg_get_indexdef
// yields a safely-quoted, schema-qualified CREATE INDEX.
func pgIndexDDL(ctx context.Context, tx *sql.Tx, schema, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT pg_catalog.pg_get_indexdef(i.indexrelid, 0, true) AS def
		   FROM pg_catalog.pg_index i
		   JOIN pg_catalog.pg_class ct ON ct.oid = i.indrelid
		   JOIN pg_catalog.pg_class ci ON ci.oid = i.indexrelid
		   JOIN pg_catalog.pg_namespace n ON n.oid = ct.relnamespace
		  WHERE n.nspname = $1 AND ct.relname = $2
		    AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint con WHERE con.conindid = i.indexrelid)
		  ORDER BY ci.relname`, schema, table)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: read indexes of %q: %w", table, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var def string
		if err := rows.Scan(&def); err != nil {
			return nil, err
		}
		out = append(out, def)
	}
	return out, rows.Err()
}

// isSplit reads the scope's split record.
func (b *postgresBackend) isSplit(ctx context.Context, key ScopeKey) (bool, error) {
	schema, _, err := b.names.names(key.wholeScope())
	if err != nil {
		return false, err
	}
	var split bool
	if err := b.admin.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM sqlmem_meta.scope_split WHERE schema_name = $1)`, schema).Scan(&split); err != nil {
		return false, fmt.Errorf("sqlmem: read the scope's split: %w", err)
	}
	return split, nil
}

// tableStates compares dumped tables with the plane's schema, reading as the
// scope's own role (the admin never reads a scope's table, dropAgentTable).
func (b *postgresBackend) tableStates(ctx context.Context, key ScopeKey, tables []TableDump) ([]tableState, error) {
	out := make([]tableState, len(tables)) // tableAbsent
	schema, role, err := b.names.names(key)
	if err != nil {
		return nil, err
	}
	var there bool
	if err := b.admin.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&there); err != nil {
		return nil, fmt.Errorf("sqlmem: scope exists: %w", err)
	}
	if !there || len(tables) == 0 {
		return out, nil
	}
	if err := b.provision(ctx, schema, role, key); err != nil {
		return nil, err
	}
	sc, err := b.acquireScope(ctx, key.Tenant, role)
	if err != nil {
		return nil, err
	}
	defer b.releaseScopeClosed(sc)
	tx, err := sc.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, b.healAuth(schema, role, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, pgStatementTimeout(restoreScopeTimeout)); err != nil {
		return nil, err
	}
	for i, t := range tables {
		if out[i], err = pgTableState(ctx, tx, schema, t); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// pgBlocked reports whether what holds the name is anything but an ordinary table
// read as it is: a view runs a query of its author's when it is read, and row
// security runs a policy. row_security_active is false for an owner that no
// policy applies to.
func pgBlocked(ctx context.Context, tx *sql.Tx, schema, table string) (there, blocked bool, err error) {
	err = tx.QueryRowContext(ctx,
		`SELECT c.relkind NOT IN ('r','p') OR pg_catalog.row_security_active(c.oid)
		   FROM pg_catalog.pg_class c
		   JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = $1 AND c.relname = $2`, schema, table).Scan(&blocked)
	if err == sql.ErrNoRows {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("sqlmem: check what %q is: %w", table, err)
	}
	return true, blocked, nil
}

// pgTableState compares one dumped table with the schema's. Values compare as
// ::text. The text of a value can depend on the session it was dumped in (a
// timestamptz's zone), so when a dumped row is found nowhere, the rows not found
// are printed by this session and the table is read once more. The live rows are
// streamed; memory holds a hash per DUMPED row, never per live row.
func pgTableState(ctx context.Context, tx *sql.Tx, schema string, t TableDump) (tableState, error) {
	there, blocked, err := pgBlocked(ctx, tx, schema, t.Name)
	switch {
	case err != nil:
		return 0, err
	case !there:
		return tableAbsent, nil
	case blocked:
		return tableBlocked, nil
	}
	live, err := pgColumns(ctx, tx, schema, t.Name)
	if err != nil {
		return 0, fmt.Errorf("sqlmem: columns of %q: %w", t.Name, err)
	}
	have := make(map[string]bool, len(live))
	for _, c := range live {
		have[c.name] = true
	}
	for _, c := range t.Columns {
		if !have[c] {
			return tableMisfit, nil
		}
	}
	from, err := pgOwnRows(ctx, tx, schema, t.Name)
	if err != nil {
		return 0, err
	}
	var n int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*)`+from).Scan(&n); err != nil {
		return 0, fmt.Errorf("sqlmem: check table %q: %w", t.Name, err)
	}
	if n == 0 {
		return tableEmpty, nil
	}
	if n < int64(len(t.Rows)) {
		return tableDiffers, nil
	}
	if len(t.Rows) == 0 {
		return tableSuperset, nil
	}
	if len(t.ColumnTypes) != len(t.Columns) {
		return 0, fmt.Errorf("sqlmem: table %q dump has %d columns but %d types", t.Name, len(t.Columns), len(t.ColumnTypes))
	}
	if err := checkPGColumnTypes(ctx, tx, t); err != nil {
		return 0, err
	}
	sel := make([]string, len(t.Columns))
	cast := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		sel[i] = q(c) + "::text"
		// #nosec G201 -- checkPGColumnTypes took it as a type's name
		cast[i] = fmt.Sprintf("($%d::%s)::text", i+1, t.ColumnTypes[i])
	}
	read := `SELECT ` + strings.Join(sel, ", ") + from
	want, err := newRowSet(t.Rows)
	if err != nil {
		return 0, err
	}
	if err := pgTickOff(ctx, tx, read, len(sel), want); err != nil {
		return 0, fmt.Errorf("sqlmem: compare table %q: %w", t.Name, err)
	}
	if want.total == 0 {
		return stateFor(n, len(t.Rows), 0), nil
	}
	// The dump's rows again, those not found as this session prints them.
	reprint := `SELECT ` + strings.Join(cast, ", ")
	again := make([][]any, len(t.Rows))
	for i, r := range t.Rows {
		again[i] = r
		k, _ := rowKey(r)
		if want.want[k] == 0 {
			continue
		}
		want.want[k]--
		cells, ptrs := textCells(len(sel))
		if err := tx.QueryRowContext(ctx, reprint, r...).Scan(ptrs...); err != nil {
			return 0, fmt.Errorf("sqlmem: compare a row of %q: %w", t.Name, err)
		}
		again[i] = textRow(cells)
		if now, _ := rowKey(again[i]); now == k {
			return tableDiffers, nil // printed the same, and not there
		}
	}
	if want, err = newRowSet(again); err != nil {
		return 0, err
	}
	if err := pgTickOff(ctx, tx, read, len(sel), want); err != nil {
		return 0, fmt.Errorf("sqlmem: compare table %q: %w", t.Name, err)
	}
	return stateFor(n, len(t.Rows), want.total), nil
}

// pgTickOff streams a table's rows past want, until every wanted row was seen.
func pgTickOff(ctx context.Context, tx *sql.Tx, read string, cols int, want *rowSet) error {
	rows, err := tx.QueryContext(ctx, read)
	if err != nil {
		return err
	}
	defer rows.Close()
	cells, ptrs := textCells(cols)
	for want.total > 0 && rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		want.tick(textRow(cells))
	}
	return rows.Err()
}

func textCells(n int) ([]sql.NullString, []any) {
	cells, ptrs := make([]sql.NullString, n), make([]any, n)
	for i := range cells {
		ptrs[i] = &cells[i]
	}
	return cells, ptrs
}

func textRow(cells []sql.NullString) []any {
	row := make([]any, len(cells))
	for i, c := range cells {
		row[i] = nullable(c)
	}
	return row
}

// pgStatementTimeout lifts the role's own statement timeout, which is sized for an
// agent's statement, to d for the transaction. The server then stops a statement by
// itself even when the runtime that sent it is gone.
func pgStatementTimeout(d time.Duration) string {
	return fmt.Sprintf(`SET LOCAL statement_timeout = %d`, d.Milliseconds())
}

// pgSetvalRe matches the setval pgSequenceDDL writes into a dump, and nothing else:
// pgSetvalForwardOnly writes the name into a FROM clause, so it must be two quoted
// names.
var pgSetvalRe = regexp.MustCompile(`^SELECT pg_catalog\.setval\('("(?:[^"']|""|'')+"\."(?:[^"']|""|'')+")', (-?[0-9]+), (true|false)\)$`)

// pgSetvalForwardOnly makes a dump's setval leave a live sequence that is
// already past it alone: a scope that has gone on since the snapshot would
// otherwise hand out ids it has used.
func pgSetvalForwardOnly(stmt string) string {
	m := pgSetvalRe.FindStringSubmatch(stmt)
	if m == nil {
		return stmt
	}
	return fmt.Sprintf(`%s FROM %s WHERE last_value < %s OR (last_value = %s AND NOT is_called)`,
		stmt, strings.ReplaceAll(m[1], `''`, `'`), m[2], m[2])
}

// pgLoad is one plane of a restore: its transaction, open until both are loaded,
// and the sequence positions to set before it commits.
type pgLoad struct {
	tx      *sql.Tx
	setvals []string
}

// restorePlanes provisions the planes, then loads each as its own role in ONE
// transaction: the schema (already-exists tolerated), the rows of each empty
// table, the foreign keys. A table that already holds every dumped row is left as
// it is, and one that holds others rolls everything back (restore_check.go). Both
// planes are loaded before the first is committed: they are two logins, so no one
// transaction can span them, and only a failure between the commits leaves part
// of the dump behind.
func (b *postgresBackend) restorePlanes(ctx context.Context, key ScopeKey, agent, doc *ScopeDump) error {
	docKey := key
	docKey.plane = planeDoc
	type plane struct {
		schema, role string
		dump         *ScopeDump
	}
	var planes []plane
	// Both are provisioned first: the admin's statements must not wait for a load.
	for _, p := range []struct {
		key  ScopeKey
		dump *ScopeDump
	}{{key.wholeScope(), agent}, {docKey, doc}} {
		if p.dump == nil {
			continue
		}
		schema, role, err := b.names.names(p.key)
		if err != nil {
			return err
		}
		if err := b.provision(ctx, schema, role, p.key); err != nil {
			return err
		}
		planes = append(planes, plane{schema, role, p.dump})
	}
	// The dump's tables may have an older shape than the stamp vouches for, or be
	// document tables from before the split, which land on the agent plane and
	// wait there for provisioning to move them.
	docSchema, _, err := b.names.names(docKey)
	if err != nil {
		return err
	}
	if err := b.unstampSchema(ctx, docSchema); err != nil {
		return err
	}
	var loads []*pgLoad
	roles := make([]string, len(planes))
	for i, p := range planes {
		roles[i] = p.role
	}
	scs, err := b.acquireScopes(ctx, docKey.Tenant, roles...)
	if err != nil {
		return err
	}
	for _, sc := range scs {
		defer b.releaseScopeClosed(sc)
	}
	for i, p := range planes {
		sc := scs[i]
		tx, err := sc.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("sqlmem: restore: %w", b.healAuth(p.schema, p.role, err))
		}
		defer func() { _ = tx.Rollback() }() // a no-op once committed
		l := &pgLoad{tx: tx}
		if err := l.load(ctx, p.schema, p.dump); err != nil {
			return err
		}
		loads = append(loads, l)
	}
	// No rollback takes a setval back, so they wait until every row is loaded.
	for _, l := range loads {
		if err := l.plainStrings(ctx); err != nil {
			return err
		}
		for _, stmt := range l.setvals {
			if err := l.runOne(ctx, stmt); err != nil {
				return fmt.Errorf("sqlmem: restore a sequence: %w", err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for i, l := range loads {
		if err := l.tx.Commit(); err != nil {
			err = fmt.Errorf("sqlmem: restore commit: %w", err)
			// A COMMIT the server refuses is a rollback; one without an answer may
			// have been carried out.
			var refused *pgconn.PgError
			if i == 0 && errors.As(err, &refused) {
				return err
			}
			return &RestorePartialError{Err: err}
		}
	}
	if doc == nil {
		return nil
	}
	// The scope now has its document plane: what appears on its agent plane under
	// a document table's name from here on is never copied across.
	if err := b.markSplit(ctx, key); err != nil {
		return &RestorePartialError{Err: err}
	}
	return nil
}

func (l *pgLoad) load(ctx context.Context, schema string, dump *ScopeDump) error {
	if _, err := l.tx.ExecContext(ctx, pgStatementTimeout(restoreScopeTimeout)); err != nil {
		return fmt.Errorf("sqlmem: restore: %w", err)
	}
	if err := l.plainStrings(ctx); err != nil {
		return err
	}
	// The statements name the schema they were exported from: another
	// installation's, or this one's under the other names version (RFC HY §5).
	// They are replayed into this installation's schema for the key.
	for _, stmt := range pgRewriteSchemaNames(dump.DDL, schema) {
		if pgSetvalRe.MatchString(stmt) {
			l.setvals = append(l.setvals, pgSetvalForwardOnly(stmt))
			continue
		}
		if err := l.replay(ctx, stmt); err != nil {
			return fmt.Errorf("sqlmem: restore DDL: %w", err)
		}
	}
	for _, t := range dump.Tables {
		if err := l.loadTable(ctx, schema, t); err != nil {
			return err
		}
	}
	// A deferred check of the rows just loaded would block the ALTER TABLEs below.
	if _, err := l.tx.ExecContext(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return fmt.Errorf("sqlmem: restore: %w", err)
	}
	if err := l.plainStrings(ctx); err != nil {
		return err
	}
	for _, stmt := range pgRewriteSchemaNames(dump.PostDDL, schema) {
		if err := l.replay(ctx, stmt); err != nil {
			return fmt.Errorf("sqlmem: restore FK: %w", err)
		}
	}
	return nil
}

// replay runs one schema statement. One whose object is already there is undone
// alone: the error would otherwise end the whole transaction.
func (l *pgLoad) replay(ctx context.Context, stmt string) error {
	if err := checkPGDumpStmt(stmt); err != nil {
		return fmt.Errorf("a schema statement of the dump is refused: %w", err)
	}
	if _, err := l.tx.ExecContext(ctx, `SAVEPOINT lc_ddl`); err != nil {
		return err
	}
	if err := l.runOne(ctx, stmt); err != nil {
		if !isAlreadyExists(err) {
			return err
		}
		if _, err := l.tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT lc_ddl`); err != nil {
			return err
		}
	}
	_, err := l.tx.ExecContext(ctx, `RELEASE SAVEPOINT lc_ddl`)
	return err
}

// runOne runs a statement of the dump as a prepared one: the server then refuses
// more than one. The driver sends a plain one without arguments in the protocol
// that runs every statement of the string.
func (l *pgLoad) runOne(ctx context.Context, stmt string) error {
	ps, err := l.tx.PrepareContext(ctx, stmt)
	if err != nil {
		return err
	}
	defer ps.Close()
	_, err = ps.ExecContext(ctx)
	return err
}

// plainStrings makes the session read '…' as checkPGDumpStmt reads it. A function
// of the scope, called by a DEFAULT or a CHECK, could have changed that, so it is
// set again before each group of statements.
func (l *pgLoad) plainStrings(ctx context.Context) error {
	if _, err := l.tx.ExecContext(ctx, `SET LOCAL standard_conforming_strings = on`); err != nil {
		return fmt.Errorf("sqlmem: restore: %w", err)
	}
	return nil
}

// loadTable inserts a table's dumped rows if the live one is empty. It locks an
// empty table against writers and looks again first, so a row written meanwhile,
// or a second restore of the same snapshot, is seen and not joined.
func (l *pgLoad) loadTable(ctx context.Context, schema string, t TableDump) error {
	state, err := pgTableState(ctx, l.tx, schema, t)
	if err == nil && state == tableEmpty && len(t.Rows) > 0 {
		if _, err = l.tx.ExecContext(ctx, `LOCK TABLE `+q(schema)+`.`+q(t.Name)+` IN SHARE ROW EXCLUSIVE MODE`); err == nil {
			state, err = pgTableState(ctx, l.tx, schema, t)
		}
	}
	if err != nil {
		return err
	}
	if why := state.inTheWay(); why != "" {
		return &RestoreSkippedError{Tables: []SkippedTable{{t.Name, why}}}
	}
	if !state.loadable() {
		return nil // every dumped row is already there
	}
	if err := checkPGColumnTypes(ctx, l.tx, t); err != nil {
		return err
	}
	return insertRowsPG(ctx, l.tx, schema, t)
}

// pgTableIsEmpty reports whether the scope-schema table currently has no rows.
func pgTableIsEmpty(ctx context.Context, db *sql.DB, schema, table string) (bool, error) {
	var one int
	err := db.QueryRowContext(ctx, fmt.Sprintf(`SELECT 1 FROM %s.%s LIMIT 1`, q(schema), q(table))).Scan(&one)
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("sqlmem: check table %q: %w", table, err)
	}
	return false, nil
}

// insertRowsPG inserts the dumped rows with per-column ::type casts so each text
// value is coerced back into its column's real type (int / vector / jsonb /
// timestamptz / …). A nil cell binds SQL NULL.
func insertRowsPG(ctx context.Context, db execer, schema string, t TableDump) error {
	if len(t.Rows) == 0 {
		return nil
	}
	if len(t.ColumnTypes) != len(t.Columns) {
		return fmt.Errorf("sqlmem: table %q dump has %d columns but %d types", t.Name, len(t.Columns), len(t.ColumnTypes))
	}
	cols := make([]string, len(t.Columns))
	marks := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		cols[i] = q(c)
		marks[i] = fmt.Sprintf("$%d::%s", i+1, t.ColumnTypes[i])
	}
	// #nosec G201 -- identifiers go through q(); checkPGColumnTypes took each ::type as a type's name
	stmt := fmt.Sprintf(`INSERT INTO %s.%s (%s) VALUES (%s)`,
		q(schema), q(t.Name), strings.Join(cols, ", "), strings.Join(marks, ", "))
	for _, row := range t.Rows {
		if _, err := db.ExecContext(ctx, stmt, row...); err != nil {
			return &restoreRowError{t.Name, err}
		}
	}
	return nil
}
