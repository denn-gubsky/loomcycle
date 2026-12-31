package sqlmem

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// errors.go — the failure classes an application calling SQL Memory over HTTP
// needs to tell apart (RFC HN §3.5): a refused statement (ErrStatement), a full
// scope (QuotaError), a timeout, and a refusal by the database itself with its
// SQLSTATE. The agent-facing text of each is unchanged; these only name what
// kind of failure it was.

// ErrScopeRoleNotOwned is a scope whose Postgres role exists on the cluster
// but was not created by this deployment. Role names are derived from the
// scope key alone and roles are cluster-wide, so a second deployment on the
// same cluster derives the first one's role for the same scope; changing its
// password, settings or grants would take it over. Nothing is changed.
var ErrScopeRoleNotOwned = errors.New("sqlmem: this scope's database role was created by another deployment on the same Postgres cluster; it is left unchanged and the scope cannot be used here. Give this deployment its own Postgres cluster")

// ErrScopeNotMigrated is a scope `loomcycle sqlmem migrate-names` skipped: its
// data is still under the legacy names while this database derives the new
// ones (RFC HY). Serving it under the new names would show an empty scope, so
// it is refused until an operator resolves it and runs the command again.
var ErrScopeNotMigrated = errors.New("sqlmem: this scope was not moved to this database's new role and schema names (loomcycle sqlmem migrate-names skipped it); its data is kept under the old names and the scope is refused until an operator resolves it")

// ErrNamesChanged is SQL Memory refusing every operation after the database's
// names changed under a running server (a rename command ran while this
// server was thought stopped). Restarting the server picks up the new names.
var ErrNamesChanged = errors.New("sqlmem: this database's role and schema names changed while this server was running (loomcycle sqlmem migrate-names or new-installation ran); SQL Memory is refused until the server restarts")

// ErrConnectionsBusy is an operation that found every SQL Memory connection of
// this server in use and none freed in time (Config.MaxConnections). Nothing
// ran, so it may be sent again.
var ErrConnectionsBusy = errors.New("sqlmem: every SQL Memory connection of this server is in use; try again shortly")

// QuotaError is a write refused because the scope is at its byte quota. Its
// text is the one the Memory tool has always shown.
type QuotaError struct {
	Size, Quota int64
}

func (e *QuotaError) Error() string {
	return fmt.Sprintf("sqlmem: scope is at its quota (%d bytes >= %d) — delete rows or drop tables before writing", e.Size, e.Quota)
}

// IsTimeout reports a statement or batch that ran out of time: the context
// deadline the Manager sets (withTimeout), or postgres cancelling it under its
// own statement_timeout (SQLSTATE 57014).
func IsTimeout(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || pgCodeIn(err, "57014")
}

// SQLState returns the SQLSTATE of a refusal by the database engine, or "" for
// any other failure. On postgres it is the server's own code. SQLite has no
// SQLSTATE, so its constraint failures are given the postgres code for the
// same condition (a unique violation is 23505 on both tiers) — an application
// that handles "already exists" must not need to know which tier it runs on.
// Other SQLite errors carry none.
func SQLState(err error) string {
	if err == nil {
		return ""
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
			return "23505"
		case sqlite3.SQLITE_CONSTRAINT_NOTNULL:
			return "23502"
		case sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
			return "23503"
		case sqlite3.SQLITE_CONSTRAINT_CHECK:
			return "23514"
		}
	}
	return ""
}

// IsDefineStatement reports whether a statement defines schema (its leading
// keyword is CREATE, ALTER or DROP) rather than changing data — the split the
// `define` verb of the sqlmem ACL type draws (RFC HN §3.3). A data-modifying
// WITH is a write: neither engine accepts DDL inside a CTE. Comments are
// stripped first, as the validator strips them, so a leading comment cannot
// hide the keyword. It reads the statement the way the postgres validator does
// (a \r ends a -- comment, dollar quotes are strings) on both tiers: where the
// tiers differ, that reading finds the keyword in more statements, never fewer,
// and a statement the validator would not run is refused before it runs.
func IsDefineStatement(statement string) bool {
	m := leadingKeywordRe.FindStringSubmatch(stripComments(strings.ReplaceAll(statement, "\r", "\n"), true))
	if m == nil {
		return false
	}
	switch strings.ToLower(m[1]) {
	case "create", "alter", "drop":
		return true
	}
	return false
}

// IsDefineStatement is the define classification on this Manager's tier: the
// leading keyword (the package's IsDefineStatement) and, on postgres, a
// SELECT … INTO, which creates a table. sql_exec refuses a leading SELECT, but
// a WITH-led one (`WITH x AS (…) SELECT * INTO t FROM x`) is a write the exec
// allow-set admits, so a leading-keyword check alone let a caller without
// define create a table. Any unquoted INTO that does not follow INSERT or
// MERGE counts, read with the lexer every postgres check shares (pgTokens), in
// both string readings, so a string, comment or dollar-quoted body cannot hide
// one or fake one. A statement that lexer cannot read is not classified here:
// the validator refuses it before it runs.
//
// SQLite has no SELECT … INTO, and a WITH there leads only SELECT, INSERT,
// UPDATE, DELETE or REPLACE, none of which creates an object: the leading
// keyword is the whole answer on that tier.
func (m *Manager) IsDefineStatement(statement string) bool {
	if IsDefineStatement(statement) {
		return true
	}
	return m.dialect == dialectPostgres && pgCreatesByInto(statement)
}

func pgCreatesByInto(statement string) bool {
	for _, backslash := range []bool{false, true} {
		toks, err := pgTokens(statement, backslash)
		if err != nil {
			return false
		}
		for i, t := range toks {
			if t.kind != tokIdent || t.quoted || !strings.EqualFold(t.text, "into") {
				continue
			}
			prev := ""
			if i > 0 && toks[i-1].kind == tokIdent && !toks[i-1].quoted {
				prev = strings.ToLower(toks[i-1].text)
			}
			if prev != "insert" && prev != "merge" {
				return true
			}
		}
	}
	return false
}

// IsReadStatement reports whether the statement is one sql_query would run (a
// SELECT, or a WITH whose body only reads) on this Manager's tier. A batch
// uses it to decide whether a statement returns rows or a count.
func (m *Manager) IsReadStatement(statement string) bool {
	return validateStatementForDialect(statement, true, m.dialect) == nil
}

// RemovesData reports whether a statement removes schema and the data in it:
// its leading keyword is DROP, ALTER or TRUNCATE (tool_modes no_delete, WP-5
// part A, ruling R5(b)). Every ALTER counts, not only ALTER … DROP: a column
// type change can lose data too, and the mode is the narrower reading. It reads
// the statement as IsDefineStatement does, comments stripped, so a leading
// comment cannot hide the keyword. CREATE and the DML verbs do not count.
func RemovesData(statement string) bool {
	m := leadingKeywordRe.FindStringSubmatch(stripComments(strings.ReplaceAll(statement, "\r", "\n"), true))
	if m == nil {
		return false
	}
	switch strings.ToLower(m[1]) {
	case "drop", "alter", "truncate":
		return true
	}
	return false
}
