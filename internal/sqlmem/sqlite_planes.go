package sqlmem

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// sqlite_planes.go — the sqlite tier's document plane: a file of its own per
// scope, <scope>.doc.db beside the agent's <scope>.db (RFC FZ Part A, D1 (b)).
//
// WHY A FILE. Every connection the agent plane opens is to the agent file, and an
// agent's SQL can neither ATTACH nor VACUUM INTO (validate.go), so a table in the
// document file is one Memory SQL cannot name, read through sqlite_dbpage, or
// rewrite by page: there is nothing of it in the file those connections have. The
// Memory tool's statement guard (memory_sql_doc_guard.go) stays as defence in
// depth, as it does on postgres, where the planes are a schema and role each.
//
// MOVING A SCOPE FROM BEFORE THE SPLIT mirrors postgres (postgres_planes.go): the
// Document tool brings the old tables up to date where they are, provisions fresh
// tables in the document file with its own DDL, and then adoptTables copies the
// rows across and drops the old tables. Rows are copied rather than the file
// renamed or the DDL replayed: what the agent file holds was within an agent's
// reach, so only the Document tool's own DDL defines the tables that carry rows
// forward, and a trigger, view or index an agent attached stays behind and is
// dropped with its table.
//
// CRASH SAFETY. All the copies and the split mark are ONE transaction on the
// document file, so the file goes from "unmarked" to "every row, marked"
// atomically: no reader — the dead-link GC above all, which reaps a body whose
// chunk row it cannot see — ever sees half a move. An unmarked document file never
// counts, so the move clears whatever its tables hold before copying. Dropping the
// old tables is a second transaction, on the agent file, after the mark (with
// secure_delete, then a VACUUM and a WAL truncate, so the moved rows do not linger
// in free pages). Each step is safe to stop after:
//   - before the copy commits: nothing in the document file counts, the agent
//     file still holds every row, and the next adoption copies them;
//   - after it commits, before the drop: the split is recorded, and the leftovers
//     are exact duplicates, which the next adoption drops (leftovers that are not
//     duplicates are quarantined, never merged: quarantineLeftovers);
//   - a failed drop is logged, not returned: the document file is complete, and
//     the next adoption (the boot pass, or the next process's first use) retries.
//
// A restore of the document plane writes its rows and the mark in one
// transaction too, under the same per-scope lock as a move (restoreScope).

// docFileSplitMark is the document file's user_version once the scope's tables
// have moved into it (or it was created that way). The header field is written
// only here: an agent's connections never open this file, and the Document
// tool's statements cannot set a PRAGMA (validate.go).
const docFileSplitMark = 1

// sqliteAdoptTimeout bounds one scope's move. It is detached from the op that
// triggered it, as on postgres: a move abandoned by a short request deadline
// would only be retried by the next one.
const sqliteAdoptTimeout = 10 * time.Minute

// adoptAttachName is the schema name the agent file is attached under, on a
// connection of the move's own that no statement but the runtime's ever uses.
const adoptAttachName = "agentplane"

// adoptLock serialises the moves of one scope (keyed by its agent file). A
// sqlite data directory belongs to one process, so a mutex is the whole lock.
func (b *sqliteBackend) adoptLock(path string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.adoptLocks == nil {
		b.adoptLocks = make(map[string]*sync.Mutex)
	}
	l, ok := b.adoptLocks[path]
	if !ok {
		l = &sync.Mutex{}
		b.adoptLocks[path] = l
	}
	return l
}

// agentTables returns which of tables exist in the scope's agent file. It never
// creates the file: a scope that only ever held documents has none.
func (b *sqliteBackend) agentTables(ctx context.Context, key ScopeKey, tables []string) ([]string, error) {
	path, err := key.wholeScope().keyPath(b.cfg.Root)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("sqlmem: stat the agent file: %w", err)
	}
	db, err := b.acquire(path)
	if err != nil {
		return nil, err
	}
	defer b.release(path)
	rows, err := db.QueryContext(ctx, `SELECT lower(name) FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: list agent-file tables: %w", err)
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	for _, t := range tables {
		if have[strings.ToLower(t)] {
			out = append(out, t)
		}
	}
	return out, nil
}

// adoptTables moves the named tables from the scope's agent file into its
// document file (Manager.AdoptAgentTables), whose tables the caller has already
// provisioned. See the file comment for the steps and why each is safe to stop
// after.
func (b *sqliteBackend) adoptTables(ctx context.Context, key ScopeKey, tables []string) error {
	for _, t := range tables {
		if !pgTableNameRe.MatchString(t) {
			return fmt.Errorf("sqlmem: %q is not a table name", t)
		}
	}
	agentPath, docPath, err := key.planeFiles(b.cfg.Root)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sqliteAdoptTimeout)
	defer cancel()
	lk := b.adoptLock(agentPath)
	lk.Lock()
	defer lk.Unlock()

	held, err := b.agentTables(ctx, key, tables)
	if err != nil {
		return err
	}
	if len(held) == 0 {
		// Even with nothing to move: the mark is what says the document file is
		// the scope's, after which nothing in the agent file is ever copied over.
		return b.markSplit(ctx, key)
	}
	if b.adoptStep != nil {
		if err := b.adoptStep(adoptStepHeld); err != nil {
			return err
		}
	}

	// Pin both files for the move, so the GC sweeps and DropScope see the scope in
	// use and leave it alone: the move's own connection is not in the pool. A scope
	// erased since its tables were listed is gone, and stays gone.
	there, err := b.pinScopeFiles(agentPath, docPath)
	if err != nil || !there {
		return err
	}
	defer b.release(agentPath)
	defer b.release(docPath)

	// A connection of the move's own, closed when it is done: the agent file is
	// attached to it, and an ATTACH left on a pooled connection would outlive the
	// move. The agent's pool keeps its own connection to the agent file; WAL lets
	// both read it, and the drop below waits out (busy_timeout) an agent write.
	db, err := openScopeDB(docPath, b.cfg.NoFlush)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("sqlmem: move document tables: %w", err)
	}
	defer func() { _ = conn.Close() }()
	split, err := docFileSplit(ctx, conn)
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS `+adoptAttachName, agentPath); err != nil {
		return fmt.Errorf("sqlmem: move document tables: attach the agent file: %w", err)
	}
	if split {
		// Leftovers in the agent file after the move are never merged: that file
		// is the plane Memory SQL writes, so a merge would turn any way past the
		// name guard into a document-plane write. Exact duplicates (a stop between
		// the move's commit and its drop) are simply dropped; anything else goes
		// to a quarantine file for an operator.
		if err := b.quarantineLeftovers(ctx, conn, agentPath, held); err != nil {
			return err
		}
	} else if err := b.copyIntoDocFile(ctx, conn, agentPath, held); err != nil {
		return err
	}
	if b.adoptStep != nil {
		if err := b.adoptStep(adoptStepMarked); err != nil {
			return err
		}
	}
	if err := dropAgentFileTables(ctx, conn, held); err != nil {
		slog.Warn("sqlmem: could not drop the moved document tables from the agent file; the next move retries", "err", err)
		return nil
	}
	compactAgentFile(ctx, conn)
	return nil
}

// pinScopeFiles pins both of a scope's files (inUse++) if the agent file still
// exists, under b.mu, the lock removeIfIdle checks and removes under. false
// means the scope was erased: nothing is pinned, and nothing created.
func (b *sqliteBackend) pinScopeFiles(agentPath, docPath string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if there, err := statExists(agentPath); err != nil || !there {
		return false, err
	}
	if there, err := statExists(docPath); err != nil || !there {
		if err == nil {
			err = fmt.Errorf("sqlmem: the scope's document file is not provisioned; provision it before moving the tables")
		}
		return false, err
	}
	if _, err := b.acquireLocked(agentPath); err != nil {
		return false, err
	}
	if _, err := b.acquireLocked(docPath); err != nil {
		if h, ok := b.open[agentPath]; ok && h.inUse > 0 {
			h.inUse--
		}
		return false, err
	}
	return true, nil
}

// copyIntoDocFile copies held's rows from the attached agent file into the
// document file's tables of the same names, and records the split, in ONE
// transaction on the document file. The document file is unmarked here, so it does
// not count: whatever its tables hold — rows a write that skipped provisioning
// left in a failed move's empty tables — is cleared first. INSERT … SELECT runs
// inside the engine, so a large scope streams page by page rather than through Go
// memory. Only columns the document file's table has are carried (an agent could
// have added one before the guard existed; it is logged and left behind).
func (b *sqliteBackend) copyIntoDocFile(ctx context.Context, conn *sql.Conn, agentPath string, held []string) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlmem: move document tables: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var orphans []string
	for _, t := range held {
		cols, err := carriedColumns(ctx, tx, t)
		if err != nil {
			return err
		}
		if cols == nil {
			// Not a table the Document tool creates any more (a migration's
			// scratch table, say): nothing in the document file takes its rows.
			orphans = append(orphans, t)
			continue
		}
		if len(cols) == 0 {
			continue
		}
		list := strings.Join(cols, ", ")
		dst, src := `main.`+quoteIdent(t), adoptAttachName+`.`+quoteIdent(t)
		// #nosec G202 -- t matched pgTableNameRe
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+dst); err != nil {
			return fmt.Errorf("sqlmem: clear %s in the unmarked document file: %w", t, err)
		}
		// #nosec G202 -- t matched pgTableNameRe and the columns come from the files' own catalogs, quoted
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+dst+` (`+list+`) SELECT `+list+` FROM `+src); err != nil {
			return fmt.Errorf("sqlmem: move %s to the document file: %w", t, err)
		}
	}
	if len(orphans) == len(held) {
		// Every table would be dropped unread for want of a place to go: the
		// document file was never provisioned. Refuse rather than lose the rows.
		return fmt.Errorf("sqlmem: the document file holds none of %v; provision it before moving the tables", held)
	}
	for _, t := range orphans {
		slog.Warn("sqlmem: dropping a document table with no document-file counterpart", "table", t)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA main.user_version = %d`, docFileSplitMark)); err != nil {
		return fmt.Errorf("sqlmem: record the scope's split: %w", err)
	}
	if b.adoptStep != nil {
		if err := b.adoptStep(adoptStepCopied); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlmem: move document tables: commit: %w", err)
	}
	return nil
}

// quarantineInfix names a quarantine file: <id>.leftover-<unix nanos>.db beside the
// scope's files. The '.' keeps it from ever reading as a scope (scopeFileBase):
// no plane opens it, ListScopes and GC skip it, and dropping the scope removes it.
const quarantineInfix = ".leftover-"

// quarantineLeftovers deals with document-named tables found in the agent file
// of a scope that is already split. Rows that duplicate the document file's
// exactly (on the columns it has) are what a stop between the move's commit and
// its drop leaves, and are simply dropped with their tables afterwards. If any
// table holds anything else — rows an older release wrote after a rollback, or
// rows planted past the name guard — every such table is copied whole into a new
// quarantine file, on this runtime-only connection, before the tables are dropped
// from the agent file. Nothing reaches the document file. A failure leaves the
// tables where they are (behind the guard) and is returned.
func (b *sqliteBackend) quarantineLeftovers(ctx context.Context, conn *sql.Conn, agentPath string, held []string) error {
	counts := map[string]int64{}
	for _, t := range held {
		n, err := leftoverRows(ctx, conn, t)
		if err != nil {
			return err
		}
		if n > 0 {
			counts[t] = n
		}
	}
	if len(counts) == 0 {
		return nil
	}
	stamp := strconv.FormatInt(time.Now().UnixNano(), 10)
	qpath := strings.TrimSuffix(agentPath, scopeFileSuffix) + quarantineInfix + stamp + scopeFileSuffix
	// Created 0600 before ATTACH, which would create it under the umask and
	// leave a window until the chmod below.
	if err := createPrivateFile(qpath); err != nil {
		return fmt.Errorf("sqlmem: quarantine leftover document tables: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS `+quarantineAttachName, qpath); err != nil {
		return fmt.Errorf("sqlmem: quarantine leftover document tables: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE `+quarantineAttachName) }()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlmem: quarantine leftover document tables: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, t := range held {
		if counts[t] == 0 {
			continue
		}
		// #nosec G202 -- t matched pgTableNameRe
		if _, err := tx.ExecContext(ctx, `CREATE TABLE `+quarantineAttachName+`.`+quoteIdent(t)+` AS SELECT * FROM `+adoptAttachName+`.`+quoteIdent(t)); err != nil {
			return fmt.Errorf("sqlmem: quarantine %s: %w", t, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlmem: quarantine leftover document tables: commit: %w", err)
	}
	if err := os.Chmod(qpath, 0o600); err != nil {
		slog.Warn("sqlmem: could not restrict the quarantine file's mode", "quarantine_stamp", stamp, "err", err)
	}
	slog.Error("sqlmem: QUARANTINED rows found under document table names in the agent file of a scope whose documents already moved out; they were NOT merged into the document file. An older release run on this data, or a write past the Memory SQL guard, put them there. Find the file with `find <sqlmem root> -name '*.leftover-<quarantine_stamp>.db'`, inspect it (docs/SQL_MEMORY.md) and merge by hand only what you trust",
		"quarantine_stamp", stamp, "rows_by_table", counts)
	return nil
}

// createPrivateFile creates an empty file at path with mode 0600, failing when
// it exists. SQLite opens an existing empty file as a new database.
func createPrivateFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- path is built from the scope's own file path
	if err != nil {
		return err
	}
	return f.Close()
}

// quarantineAttachName is the schema a quarantine file is attached under, on the
// move's own connection.
const quarantineAttachName = "quarantine"

// leftoverRows counts a leftover agent-file table's rows that do not duplicate a
// row of the document file's table on the columns that table has. A table the
// document file lacks, or that shares no column with it, counts every row.
func leftoverRows(ctx context.Context, conn *sql.Conn, table string) (int64, error) {
	cols, err := carriedColumns(ctx, conn, table)
	if err != nil {
		return 0, err
	}
	src := adoptAttachName + `.` + quoteIdent(table)
	// #nosec G202 -- table matched pgTableNameRe and the columns come from the files' own catalogs, quoted
	q := `SELECT count(*) FROM ` + src
	if len(cols) > 0 {
		list := strings.Join(cols, ", ")
		// #nosec G202 -- as above
		q = `SELECT count(*) FROM (SELECT ` + list + ` FROM ` + src + ` EXCEPT SELECT ` + list + ` FROM main.` + quoteIdent(table) + `)`
	}
	var n int64
	if err := conn.QueryRowContext(ctx, q).Scan(&n); err != nil {
		return 0, fmt.Errorf("sqlmem: compare the agent file's %s with the document file: %w", table, err)
	}
	return n, nil
}

// carriedColumns returns the quoted columns a table's rows carry from the agent
// file into the document file: those the document file's table has. nil when the
// document file has no such table.
func carriedColumns(ctx context.Context, tx queryer, table string) ([]string, error) {
	docCols, err := tableColumns(ctx, tx, "main", table)
	if err != nil || len(docCols) == 0 {
		return nil, err
	}
	agentCols, err := tableColumns(ctx, tx, adoptAttachName, table)
	if err != nil {
		return nil, err
	}
	inAgent := map[string]bool{}
	for _, c := range agentCols {
		inAgent[strings.ToLower(c)] = true
	}
	inDoc := map[string]bool{}
	cols := []string{}
	for _, c := range docCols {
		inDoc[strings.ToLower(c)] = true
		if inAgent[strings.ToLower(c)] {
			cols = append(cols, quoteIdent(c))
		}
	}
	for _, c := range agentCols {
		if !inDoc[strings.ToLower(c)] {
			slog.Warn("sqlmem: dropping a column an agent added to a document table", "table", table, "column", c)
		}
	}
	return cols, nil
}

// dropAgentFileTables drops the moved tables from the attached agent file in one
// transaction. Foreign keys are off for it: an agent table that once REFERENCED a
// document table would otherwise make the implicit delete fail and wedge the move
// for good. Dropping a table takes its indexes and triggers with it. secure_delete
// zeroes the pages the tables free, so the moved rows are not left readable in the
// agent file's free pages, which page-level access (sqlite_dbpage) reaches.
func dropAgentFileTables(ctx context.Context, conn *sql.Conn, held []string) error {
	for _, p := range []string{`PRAGMA foreign_keys = OFF`, `PRAGMA ` + adoptAttachName + `.secure_delete = ON`} {
		if _, err := conn.ExecContext(ctx, p); err != nil {
			return err
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, t := range held {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+adoptAttachName+`.`+quoteIdent(t)); err != nil {
			return fmt.Errorf("drop %s: %w", t, err)
		}
	}
	return tx.Commit()
}

// compactAgentFile gives the space the moved tables left back to the disk and
// clears the agent file's WAL, which still holds earlier images of their pages.
// Best-effort: an agent transaction open on the file makes it busy, and the zeroed
// free pages (secure_delete) already hold nothing; it is logged, not returned.
func compactAgentFile(ctx context.Context, conn *sql.Conn) {
	if _, err := conn.ExecContext(ctx, `VACUUM `+adoptAttachName); err != nil {
		slog.Warn("sqlmem: could not compact the agent file after moving its document tables out", "err", err)
		return
	}
	var busy, logFrames, checkpointed int64
	err := conn.QueryRowContext(ctx, `PRAGMA `+adoptAttachName+`.wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed)
	if err != nil || busy != 0 {
		slog.Warn("sqlmem: could not clear the agent file's WAL after moving its document tables out", "busy", busy, "err", err)
	}
}

// markSplit records in the scope's document file that the file is the scope's
// document plane.
func (b *sqliteBackend) markSplit(ctx context.Context, key ScopeKey) error {
	_, docPath, err := key.planeFiles(b.cfg.Root)
	if err != nil {
		return err
	}
	db, err := b.acquire(docPath)
	if err != nil {
		return err
	}
	defer b.release(docPath)
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, docFileSplitMark)); err != nil {
		return fmt.Errorf("sqlmem: record the scope's split: %w", err)
	}
	return nil
}

// docFileSplit reports whether the document file carries the split mark.
func docFileSplit(ctx context.Context, q rowQueryer) (bool, error) {
	var v int64
	if err := q.QueryRowContext(ctx, `PRAGMA main.user_version`).Scan(&v); err != nil {
		return false, fmt.Errorf("sqlmem: read the document file's mark: %w", err)
	}
	return v == docFileSplitMark, nil
}

// tableColumns lists a table's columns in one schema of the connection, in order;
// empty when the table does not exist there.
func tableColumns(ctx context.Context, tx queryer, schema, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?, ?) ORDER BY cid`, table, schema)
	if err != nil {
		return nil, fmt.Errorf("sqlmem: columns of %s.%s: %w", schema, table, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// queryer is satisfied by *sql.Tx and *sql.Conn.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// quoteIdent double-quotes a sqlite identifier.
func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
