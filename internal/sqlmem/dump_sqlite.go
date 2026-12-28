package sqlmem

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// dump_sqlite.go — the sqlite tier of the snapshot dump seam (RFC AA Phase 3e).
// listScopes recovers scope identity from the on-disk path layout; export/
// restore move a scope's schema + data via sqlite_master + plain SELECT/INSERT.

// listScopes walks the durable scope tree and recovers each scope's ScopeKey
// from its path: <root>/<tenant>/<scope>/<id>.db, or <id>.doc.db for a scope that
// so far holds only documents. A scope with both files is listed once. The run
// subtree (<root>/run, which is NOT tenant-keyed) is skipped — run scopes are
// never snapshotted.
//
// Identity recovery from the path is exact for the validated key space: tenant/
// scope/scope_id are charset-validated upstream ([A-Za-z0-9_-]), and sanitize is
// a no-op on that charset — so the path segments ARE the original components. A
// component that did carry an out-of-charset character would be recovered in its
// sanitized form, which is still a STABLE identity (sanitize is idempotent on
// its own output: a restore re-derives the same file), so the scope round-trips
// regardless; only the literal pre-sanitize string would differ.
//
// A tenant walks only <root>/<tenant>, and a missing directory is no scopes.
func (b *sqliteBackend) listScopes(ctx context.Context, tenant string) ([]ScopeKey, error) {
	runDir := filepath.Join(b.cfg.Root, runScope)
	start := b.cfg.Root
	if tenant != "" {
		dir, err := sanitize(tenant)
		if err != nil {
			return nil, err
		}
		start = filepath.Join(b.cfg.Root, dir)
		if ok, err := statExists(start); err != nil || !ok {
			return nil, err
		}
	}
	var out []ScopeKey
	seen := map[string]bool{}
	err := filepath.WalkDir(start, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil // skip unreadable entries
		}
		if d.IsDir() {
			if path == runDir {
				return filepath.SkipDir
			}
			return nil
		}
		base, _, ok := scopeFileBase(path)
		if !ok || seen[base] {
			return nil // skip -wal/-shm, non-db files, and a scope's second file
		}
		rel, rerr := filepath.Rel(b.cfg.Root, base)
		if rerr != nil {
			return nil
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) != 3 {
			return nil // a durable scope is exactly <tenant>/<scope>/<id>
		}
		seen[base] = true
		if tenant != "" {
			parts[0] = tenant // the walk is that tenant's directory
		}
		out = append(out, ScopeKey{
			Tenant:  parts[0],
			Scope:   parts[1],
			ScopeID: parts[2],
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("sqlmem: list scopes: %w", err)
	}
	return out, nil
}

// scopeExists answers without opening (and so creating) a file that is not
// there. For the scope as a whole, either file will do. For the document plane,
// the document file must carry the split mark: until the scope's tables have
// moved into it, the agent file holds the scope's documents and the document
// file — if any — holds provisioned, empty tables that are not yet the answer.
func (b *sqliteBackend) scopeExists(ctx context.Context, key ScopeKey) (bool, error) {
	agent, doc, err := key.planeFiles(b.cfg.Root)
	if err != nil {
		return false, err
	}
	docThere, err := statExists(doc)
	if err != nil || !key.isDoc() {
		if err != nil || docThere {
			return docThere, err
		}
		return statExists(agent)
	}
	if !docThere {
		return false, nil
	}
	db, err := b.acquire(doc)
	if err != nil {
		return false, err
	}
	defer b.release(doc)
	return docFileSplit(ctx, db)
}

// statExists reports whether a file exists, without opening it.
func statExists(path string) (bool, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("sqlmem: stat scope: %w", err)
	}
	return true, nil
}

// exportScope dumps the key's plane of a scope — its file's schema (CREATE
// statements from sqlite_master, tables before indexes) and every user table's
// rows.
func (b *sqliteBackend) exportScope(ctx context.Context, key ScopeKey) (*ScopeDump, error) {
	path, err := key.keyPath(b.cfg.Root)
	if err != nil {
		return nil, err
	}
	// A plane with no file has nothing to dump, and opening it would create it: a
	// scope that only ever held documents would grow an empty agent file.
	if there, err := statExists(path); err != nil || !there {
		return &ScopeDump{}, err
	}
	db, err := b.acquire(path)
	if err != nil {
		return nil, err
	}
	defer b.release(path)

	dump := &ScopeDump{}
	shadow, err := shadowTables(ctx, db)
	if err != nil {
		return nil, err
	}

	// Schema DDL: the verbatim CREATE statements. Tables first (type ordering),
	// then explicit indexes; auto-indexes from PK/UNIQUE have sql IS NULL and are
	// excluded (the table DDL recreates them). sqlite_% internal objects skipped,
	// and so are a virtual table's shadow tables: its own CREATE makes them again.
	ddlRows, err := db.QueryContext(ctx,
		`SELECT sql, tbl_name, type, name FROM sqlite_master
		   WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%'
		   ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'index' THEN 1 ELSE 2 END, name`)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: read schema: %w", err)
	}
	for ddlRows.Next() {
		var s, tbl, typ, name string
		if err := ddlRows.Scan(&s, &tbl, &typ, &name); err != nil {
			ddlRows.Close()
			return nil, err
		}
		if shadow[tbl] {
			continue
		}
		dump.DDL = append(dump.DDL, s)
		if typ == "table" && sqliteContentlessRe.MatchString(s) {
			dump.LeftOut = append(dump.LeftOut, fmt.Sprintf("the search index of the contentless FTS5 table %q, which keeps no text to rebuild it from", name))
		}
	}
	if err := ddlRows.Err(); err != nil {
		ddlRows.Close()
		return nil, err
	}
	ddlRows.Close()

	// Table list (data order = name order; FK-free within a single agent scope).
	var tables []string
	tblRows, err := db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: read table list: %w", err)
	}
	for tblRows.Next() {
		var n string
		if err := tblRows.Scan(&n); err != nil {
			tblRows.Close()
			return nil, err
		}
		if shadow[n] {
			continue // the virtual table's own rows rebuild it
		}
		tables = append(tables, n)
	}
	if err := tblRows.Err(); err != nil {
		tblRows.Close()
		return nil, err
	}
	tblRows.Close()

	for _, t := range tables {
		td, err := b.exportTableSQLite(ctx, db, t)
		if err != nil {
			return nil, err
		}
		dump.Tables = append(dump.Tables, *td)
	}
	return dump, nil
}

// exportTableSQLite reads one table's columns + rows, JSON-normalizing each
// value (UTF-8 []byte → string; binary []byte → the $b64 tagged form; int64 →
// the $int tagged form to survive JSON without precision/storage-class drift).
func (b *sqliteBackend) exportTableSQLite(ctx context.Context, db *sql.DB, table string) (*TableDump, error) {
	// Named columns, not *: that includes generated columns, which no INSERT takes.
	cols, _, err := sqliteColumns(ctx, db, table)
	if err != nil {
		return nil, err
	}
	// #nosec G202 -- the names come from the scope's own schema and are quoted
	rows, err := db.QueryContext(ctx, `SELECT `+quoteIdents(cols)+` FROM `+quoteIdent(table))
	if err != nil {
		return nil, fmt.Errorf("sqlmem: read table %q: %w", table, err)
	}
	defer rows.Close()
	td := &TableDump{Name: table, Columns: cols}
	for rows.Next() {
		scan := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range scan {
			ptrs[i] = &scan[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		for i, v := range scan {
			scan[i] = dumpValue(v)
		}
		td.Rows = append(td.Rows, scan)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return td, nil
}

// dumpValue is a scanned value in the form a dump's row holds it.
func dumpValue(v any) any {
	switch x := v.(type) {
	case []byte:
		if utf8.Valid(x) {
			return string(x)
		}
		return map[string]any{b64Key: base64.StdEncoding.EncodeToString(x)}
	case int64:
		// Tag so the value survives JSON exactly (a bare number would
		// decode to float64 — precision loss + INTEGER→REAL drift).
		return map[string]any{intKey: strconv.FormatInt(x, 10)}
	case string:
		if !utf8.ValidString(x) {
			return map[string]any{textKey: base64.StdEncoding.EncodeToString([]byte(x))}
		}
	case float64:
		if math.IsInf(x, 0) {
			return map[string]any{realKey: strconv.FormatFloat(x, 'g', -1, 64)}
		}
	}
	return v
}

// sqliteContentlessRe matches the CREATE of an FTS5 table that keeps no text of
// its own and reads none from elsewhere (content=”): its rows read as NULLs.
var sqliteContentlessRe = regexp.MustCompile(`(?is)^\s*create\s+virtual\s+table\b.*\busing\s+fts5\b.*\bcontent\s*=\s*(?:''|"")`)

// sqliteColumns lists the columns of the file's table that an INSERT takes, in
// order, and the generated ones, lower-cased. A virtual table's hidden columns are
// in neither.
func sqliteColumns(ctx context.Context, r queryer, table string) (cols []string, generated map[string]bool, err error) {
	rows, err := r.QueryContext(ctx, `SELECT name, hidden FROM pragma_table_xinfo(?, 'main') ORDER BY cid`, table)
	if err != nil {
		return nil, nil, fmt.Errorf("sqlmem: columns of %q: %w", table, err)
	}
	defer rows.Close()
	generated = map[string]bool{}
	for rows.Next() {
		var name string
		var hidden int
		if err := rows.Scan(&name, &hidden); err != nil {
			return nil, nil, err
		}
		switch hidden {
		case 0:
			cols = append(cols, name)
		case 2, 3: // GENERATED ALWAYS … VIRTUAL, … STORED
			generated[strings.ToLower(name)] = true
		}
	}
	return cols, generated, rows.Err()
}

// withoutColumns is t without the named (lower-case) columns: a dump from before
// the export left generated columns out carries them, and the table computes them.
func withoutColumns(t TableDump, drop map[string]bool) TableDump {
	var keep []int
	for i, c := range t.Columns {
		if !drop[strings.ToLower(c)] {
			keep = append(keep, i)
		}
	}
	if len(keep) == len(t.Columns) {
		return t
	}
	out := TableDump{Name: t.Name, Columns: make([]string, len(keep)), Rows: make([][]any, len(t.Rows))}
	for i, from := range keep {
		out.Columns[i] = t.Columns[from]
	}
	for r, row := range t.Rows {
		out.Rows[r] = make([]any, len(keep))
		for i, from := range keep {
			if from < len(row) {
				out.Rows[r][i] = row[from]
			}
		}
	}
	return out
}

// quoteIdents is a quoted column list.
func quoteIdents(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = quoteIdent(n)
	}
	return strings.Join(out, ", ")
}

// isSplit reads the document file's mark, without creating the file.
func (b *sqliteBackend) isSplit(ctx context.Context, key ScopeKey) (bool, error) {
	key.plane = planeDoc
	return b.scopeExists(ctx, key)
}

// tableStates compares dumped tables with the plane's file. A document file
// without the split mark does not count: a restore clears it.
func (b *sqliteBackend) tableStates(ctx context.Context, key ScopeKey, tables []TableDump) ([]tableState, error) {
	out := make([]tableState, len(tables)) // tableAbsent
	path, err := key.keyPath(b.cfg.Root)
	if err != nil {
		return nil, err
	}
	there, err := statExists(path)
	if key.isDoc() {
		there, err = b.isSplit(ctx, key)
	}
	if err != nil || !there {
		return out, err
	}
	db, err := b.acquire(path)
	if err != nil {
		return nil, err
	}
	defer b.release(path)
	shadow, err := shadowTables(ctx, db)
	if err != nil {
		return nil, err
	}
	for i, t := range tables {
		if shadow[t.Name] {
			continue // never loaded (restoreScope), so nothing to compare
		}
		if out[i], err = sqliteTableState(ctx, db, t); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// sqliteTableState compares one dumped table with the file's.
func sqliteTableState(ctx context.Context, r planeReader, t TableDump) (tableState, error) {
	// Anything but a table under the name is not read: a view would run a query of
	// its author's.
	var kind string
	err := r.QueryRowContext(ctx, `SELECT type FROM pragma_table_list WHERE schema = 'main' AND name = ? COLLATE NOCASE`, t.Name).Scan(&kind)
	switch {
	case err == sql.ErrNoRows:
		return tableAbsent, nil
	case err != nil:
		return 0, fmt.Errorf("sqlmem: check what %q is: %w", t.Name, err)
	case kind == "view":
		return tableBlocked, nil
	}
	live, generated, err := sqliteColumns(ctx, r, t.Name)
	if err != nil {
		return 0, err
	}
	t = withoutColumns(t, generated)
	have := make(map[string]bool, len(live))
	for _, c := range live {
		have[strings.ToLower(c)] = true
	}
	for _, c := range t.Columns {
		if !have[strings.ToLower(c)] {
			return tableMisfit, nil
		}
	}
	var n int64
	// #nosec G202 -- the name is quoted
	if err := r.QueryRowContext(ctx, `SELECT count(*) FROM `+quoteIdent(t.Name)).Scan(&n); err != nil {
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
	want, err := newRowSet(t.Rows)
	if err != nil {
		return 0, err
	}
	// #nosec G202 -- the names are quoted
	rows, err := r.QueryContext(ctx, `SELECT `+quoteIdents(t.Columns)+` FROM `+quoteIdent(t.Name))
	if err != nil {
		return 0, fmt.Errorf("sqlmem: compare table %q: %w", t.Name, err)
	}
	defer rows.Close()
	scan := make([]any, len(t.Columns))
	ptrs := make([]any, len(t.Columns))
	for i := range scan {
		ptrs[i] = &scan[i]
	}
	for want.total > 0 && rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return 0, fmt.Errorf("sqlmem: compare table %q: %w", t.Name, err)
		}
		for i, v := range scan {
			scan[i] = dumpValue(v)
		}
		want.tick(scan)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("sqlmem: compare table %q: %w", t.Name, err)
	}
	return stateFor(n, len(t.Rows), want.total), nil
}

// restorePlanes loads a dump's parts, each into its own file in one transaction:
// the schema (already-exists tolerated), then each table that is empty. One that
// already holds every dumped row is left as it is (so a re-restore is a no-op),
// and one that holds others rolls both files back (restore_check.go). Both files
// are loaded before the first is committed. sqlite rolls a failed COMMIT back, so
// only a failure of the second leaves part of the dump behind.
//
// The document part runs under the scope's move lock, taken before either file is
// written: a move takes it first too.
func (b *sqliteBackend) restorePlanes(ctx context.Context, key ScopeKey, agent, doc *ScopeDump) error {
	agentPath, docPath, err := key.planeFiles(b.cfg.Root)
	if err != nil {
		return err
	}
	if doc != nil {
		lk := b.adoptLock(agentPath)
		lk.Lock()
		defer lk.Unlock()
	}
	var loaded []*sql.Tx
	for _, p := range []struct {
		path string
		dump *ScopeDump
	}{{agentPath, agent}, {docPath, doc}} {
		if p.dump == nil {
			continue
		}
		db, err := b.acquire(p.path)
		if err != nil {
			return err
		}
		defer b.release(p.path)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }() // a no-op once committed
		if err := b.loadFile(ctx, tx, p.dump, p.path == docPath); err != nil {
			return err
		}
		loaded = append(loaded, tx)
	}
	for i, tx := range loaded {
		if err := tx.Commit(); err != nil {
			err = fmt.Errorf("sqlmem: restore commit: %w", err)
			if i > 0 {
				return &RestorePartialError{Err: err}
			}
			return err
		}
	}
	return nil
}

// loadFile replays a dump part's schema and rows inside tx. Foreign keys are
// checked at COMMIT, so the order of the tables does not matter.
//
// Into the document file it also writes the split mark, in the same transaction
// as the rows: a restore stopped before it commits leaves an unmarked, empty
// document file, which never counts, rather than rows that would outrank the agent
// file's at the next move. A document file not yet marked does not count either
// way, so its tables are cleared rather than kept.
func (b *sqliteBackend) loadFile(ctx context.Context, tx *sql.Tx, dump *ScopeDump, isDoc bool) error {
	if _, err := tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON"); err != nil {
		return fmt.Errorf("sqlmem: defer FK: %w", err)
	}
	for _, stmt := range append(append([]string{}, dump.DDL...), dump.PostDDL...) {
		if _, err := tx.ExecContext(ctx, stmt); err != nil && !isSQLiteAlreadyExists(err) && !isSQLiteReservedName(err) {
			return fmt.Errorf("sqlmem: restore DDL: %w", err)
		}
	}
	// An archive from before export left shadow tables out still carries them.
	// Their rows are the engine's, rebuilt by loading the virtual table itself, and
	// a defensive connection refuses writes to them anyway.
	shadow, err := shadowTables(ctx, tx)
	if err != nil {
		return err
	}
	replace := false
	if isDoc {
		split, err := docFileSplit(ctx, tx)
		if err != nil {
			return err
		}
		replace = !split
	}
	for _, t := range dump.Tables {
		if shadow[t.Name] {
			continue
		}
		if replace {
			// #nosec G202 -- the name comes from the dump's own table list, quoted
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+quoteIdent(t.Name)); err != nil {
				return fmt.Errorf("sqlmem: clear %q in the unmarked document file: %w", t.Name, err)
			}
		}
		state, err := sqliteTableState(ctx, tx, t)
		if err != nil {
			return err
		}
		if why := state.inTheWay(); why != "" {
			return &RestoreSkippedError{Tables: []SkippedTable{{t.Name, why}}}
		}
		if !state.loadable() {
			continue // every dumped row is already there
		}
		_, generated, err := sqliteColumns(ctx, tx, t.Name)
		if err != nil {
			return err
		}
		if err := insertRows(ctx, tx, withoutColumns(t, generated), "?"); err != nil {
			return err
		}
	}
	if !isDoc {
		return nil
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA main.user_version = %d`, docFileSplitMark)); err != nil {
		return fmt.Errorf("sqlmem: record the scope's split: %w", err)
	}
	if b.adoptStep != nil {
		return b.adoptStep(adoptStepRestored)
	}
	return nil
}

// shadowTables names the scope's shadow tables: those a virtual table (FTS5,
// R-tree, …) creates and owns. Runtime code, never agent SQL, reads the pragma.
func shadowTables(ctx context.Context, db queryer) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_list WHERE schema = 'main' AND type = 'shadow'`)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: list shadow tables: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

// isSQLiteReservedName reports the refusal a defensive connection gives a CREATE
// of a shadow table's name, which an older archive's DDL carries: the virtual
// table's own CREATE, replayed before it, has already made that table.
func isSQLiteReservedName(err error) bool {
	return err != nil && strings.Contains(err.Error(), "object name reserved for internal use")
}

// isSQLiteAlreadyExists reports the modernc "table/index already exists" error
// string (the pure-Go driver surfaces it as text, not a typed code).
func isSQLiteAlreadyExists(err error) bool {
	return err != nil && strings.Contains(err.Error(), "already exists")
}

// insertRows inserts every dumped row into the table. placeholder is "?"
// (sqlite) or "" to request $N positional placeholders (postgres, via
// insertRowsPG). Values are run through bindValue so a $b64-tagged binary value
// is decoded back to []byte.
func insertRows(ctx context.Context, q execer, t TableDump, placeholder string) error {
	if len(t.Rows) == 0 {
		return nil
	}
	cols := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		cols[i] = `"` + strings.ReplaceAll(c, `"`, `""`) + `"`
	}
	marks := make([]string, len(t.Columns))
	for i := range marks {
		marks[i] = placeholder
	}
	stmt := fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s)`,
		strings.ReplaceAll(t.Name, `"`, `""`), strings.Join(cols, ", "), strings.Join(marks, ", "))
	for _, row := range t.Rows {
		args := make([]any, len(row))
		for i, v := range row {
			b, err := bindValue(v)
			if err != nil {
				return fmt.Errorf("sqlmem: restore row in %q: %w", t.Name, err)
			}
			args[i] = b
		}
		if _, err := q.ExecContext(ctx, stmt, args...); err != nil {
			return fmt.Errorf("sqlmem: restore insert into %q: %w", t.Name, err)
		}
	}
	return nil
}

// execer is satisfied by *sql.DB and *sql.Tx — insertRows runs on either.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// bindValue converts a dumped (possibly JSON-round-tripped) value into a driver
// argument. The tagged forms are decoded back to their exact type: $b64 → []byte
// (BLOB), $int → int64 (so a large integer keeps full precision and INTEGER
// storage class). Everything else (string / float64 / bool / nil) binds as-is.
func bindValue(v any) (any, error) {
	if m, ok := v.(map[string]any); ok {
		if enc, ok := m[b64Key].(string); ok {
			raw, err := base64.StdEncoding.DecodeString(enc)
			if err != nil {
				return nil, fmt.Errorf("decode binary value: %w", err)
			}
			return raw, nil
		}
		if enc, ok := m[textKey].(string); ok {
			raw, err := base64.StdEncoding.DecodeString(enc)
			if err != nil {
				return nil, fmt.Errorf("decode text value: %w", err)
			}
			return string(raw), nil
		}
		if s, ok := m[realKey].(string); ok {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return nil, fmt.Errorf("decode real value: %w", err)
			}
			return f, nil
		}
		if s, ok := m[intKey].(string); ok {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("decode integer value: %w", err)
			}
			return n, nil
		}
	}
	return v, nil
}
