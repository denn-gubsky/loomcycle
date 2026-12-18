package builtin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// memory_sql_api.go — the one implementation of SQL Memory's statement path,
// shared by the Memory tool's sql_query / sql_exec (in a run and over MCP) and
// the HTTP SQL Memory routes (RFC HN). Each call resolves its scope through the
// same gate (resolveSqlScope: the caller's sql_scopes, isolation), runs the
// same document-table guard, the same Manager methods (validator, widths,
// limits, quota) and writes the same audit record; only the rendering differs.
// A failure is a *SQLFailure: the tool's own result (text and classification,
// what a model reads) plus the code an application branches on (§3.5).

// The failure codes of RFC HN §3.5, plus invalid_request for a call whose
// shape is wrong before any statement is read (no scope, a bad argument).
const (
	SQLCodeInvalidRequest   = "invalid_request"
	SQLCodeInvalidStatement = "invalid_statement"
	SQLCodeScopeDenied      = "scope_denied"
	SQLCodeDefineDenied     = "define_denied"
	SQLCodeReadOnly         = "read_only"
	SQLCodeQuotaExceeded    = "quota_exceeded"
	SQLCodeTimeout          = "timeout"
	SQLCodeSQLError         = "sql_error"
	SQLCodeDisabled         = "sqlmem_disabled"
	// SQLCodeTxnOpen: a workspace program's statement while its run holds an
	// explicit transaction open on the scope (RFC IO).
	SQLCodeTxnOpen = "sql_txn_open"
)

// sqlTxnRoute decides once, for one statement, whether it runs on the run
// tree's open transaction (txn), or is refused (f). A workspace program's
// statement (RFC IO) never runs on it: the transaction is keyed on the run
// tree, so the statement would join the agent's transaction, its error would
// abort it on Postgres, and its writes would commit or roll back with the
// agent's. It is refused while one is open and otherwise always takes the
// plain path, so a transaction the agent opens after this read is never
// joined: on SQLite the plain statement waits for the scope's one connection,
// on Postgres it runs on its own. Running it beside an open transaction
// instead is no option: on SQLite that waits on the connection the agent's
// transaction holds.
func (m *Memory) sqlTxnRoute(ctx context.Context, op, txnID string) (txn bool, f *SQLFailure) {
	open := m.txnOpen
	if open == nil {
		open = m.SqlMem.InTxn
	}
	inTxn := txnID != "" && open(txnID)
	if _, app := tools.AppCallOf(ctx); !app {
		return inTxn, nil
	}
	if inTxn {
		return false, newSQLFailure(SQLCodeTxnOpen, errBusiness(op+": the run has a SQL transaction open on this scope, and a workspace program's statement would run inside it",
			"Wait until the agent commits or rolls back (sql_commit or sql_rollback), then send the statement again."))
	}
	return false, nil
}

// SQLFailure is a failed SQL Memory call.
type SQLFailure struct {
	// Code is one of the SQLCode* values.
	Code string
	// SQLState is the database's SQLSTATE for a sql_error, else "".
	SQLState string
	// StatementIndex is the failed statement's position in a batch, from 0;
	// -1 when the failure is not one statement's.
	StatementIndex int
	// Result is the failure as the Memory tool returns it.
	Result tools.Result
}

func (f *SQLFailure) Error() string { return f.Result.Text }

// toolResult is the failure as the tool returns it, with the code and
// SQLSTATE on its error info (the MCP structured error carries them).
func (f *SQLFailure) toolResult() tools.Result {
	res := f.Result
	info := tools.ErrorInfo{}
	if res.Error != nil {
		info = *res.Error // a copy: never write through the tool's own value
	}
	info.Code, info.SQLState = f.Code, f.SQLState
	res.Error = &info
	return res
}

// SQLStatement is one statement of an off-run batch.
type SQLStatement struct {
	Statement string
	Args      []any
}

// SQLTable is one table of a scope as the schema read reports it.
type SQLTable = sqlmem.TableSchema

func newSQLFailure(code string, res tools.Result) *SQLFailure {
	return &SQLFailure{Code: code, StatementIndex: -1, Result: res}
}

// sqlDisabledFailure is the answer when the server runs without SQL Memory.
func sqlDisabledFailure() *SQLFailure {
	return newSQLFailure(SQLCodeDisabled, errBusiness("SQL Memory is not enabled on this server (a Postgres store needs LOOMCYCLE_SQLMEM_PG_DSN; storage.sqlmem_enabled: false turns it off)",
		"Use the key/value ops (get, set, search) instead, or ask an operator to enable SQL Memory."))
}

// scopeFailure is resolveSqlScope's refusal: the scope is not this caller's
// (permission, or nothing to key it on) or was named wrongly (validation).
func scopeFailure(err error) *SQLFailure {
	res := memErr(err.Error(), err)
	code := SQLCodeScopeDenied
	if res.Error != nil && res.Error.Category == tools.CategoryValidation {
		code = SQLCodeInvalidRequest
	}
	return newSQLFailure(code, res)
}

// sqlErrorFailure classifies an error the Manager (or $embed) returned. The
// text is the tool's own ("<op>: <error>"); a failure no classifier knew is
// given the category its code implies, so every SQL failure carries one.
func sqlErrorFailure(op string, err error) *SQLFailure {
	code, state := sqlCodeOf(err)
	var refusal *memRefusal
	if errors.As(err, &refusal) && code == SQLCodeSQLError {
		code = SQLCodeInvalidRequest // an $embed refusal: nothing ran
	}
	res := memErr(fmt.Sprintf("%s: %s", op, err), err)
	if res.Error == nil || res.Error.Category == "" {
		cat, retry, next := sqlCodeCategory(code, state)
		info := tools.ErrorInfo{Category: cat, Retryable: retry, Description: next}
		if res.Error != nil {
			info.CallFormat = res.Error.CallFormat
		}
		res.Error = &info
	}
	return &SQLFailure{Code: code, SQLState: state, StatementIndex: -1, Result: res}
}

// sqlCodeOf names the class of a Manager error.
func sqlCodeOf(err error) (code, sqlstate string) {
	var quota *sqlmem.QuotaError
	var stmt *sqlmem.ErrStatement
	switch {
	case errors.As(err, &quota):
		return SQLCodeQuotaExceeded, ""
	case errors.Is(err, sqlmem.ErrReadOnlyBatch):
		return SQLCodeReadOnly, ""
	case sqlmem.IsTimeout(err):
		return SQLCodeTimeout, sqlmem.SQLState(err)
	case errors.As(err, &stmt):
		return SQLCodeInvalidStatement, ""
	}
	return SQLCodeSQLError, sqlmem.SQLState(err)
}

// sqlCodeCategory is the error category of a code no classifier decided, and
// the next step to say. A database refusal is read by SQLSTATE class: an
// integrity violation (23) is the data's state, a serialization failure or
// deadlock (40) clears on a retry, anything else is the statement as written.
func sqlCodeCategory(code, state string) (tools.ErrorCategory, bool, string) {
	switch code {
	case SQLCodeInvalidRequest, SQLCodeInvalidStatement:
		return tools.CategoryValidation, false, "Fix the statement or its arguments and send it again."
	case SQLCodeScopeDenied, SQLCodeDefineDenied, SQLCodeReadOnly:
		return tools.CategoryPermission, false, "Use a scope this caller may use for this statement, or ask an operator."
	case SQLCodeQuotaExceeded:
		return tools.CategoryBusiness, false, "Delete rows or drop tables in this scope, or ask an operator to raise its quota."
	case SQLCodeTimeout:
		return tools.CategoryTransient, true, "Retry, or make the statement cheaper (an index, a narrower WHERE, a LIMIT)."
	case SQLCodeDisabled:
		return tools.CategoryBusiness, false, "SQL Memory is off on this server."
	}
	switch {
	case strings.HasPrefix(state, "23"):
		return tools.CategoryBusiness, false, "The change conflicts with the data already there (a duplicate key or a broken constraint); change the values or update the existing row."
	case strings.HasPrefix(state, "40"):
		return tools.CategoryTransient, true, "A concurrent transaction conflicted with this one; retry."
	}
	return tools.CategoryValidation, false, "Fix the statement (see the database's message) and send it again."
}

// sqlStatementFailure is a refusal of a statement's text before it runs.
func sqlStatementFailure(op string) *SQLFailure {
	return newSQLFailure(SQLCodeInvalidStatement, errValidation(op+": missing required field: statement", "Pass the SQL text in statement."))
}

// defineDenied refuses a CREATE, ALTER or DROP on a scope the caller's policy
// names in DefineDeniedScopes (the sqlmem `define` verb, RFC HN §3.3), and
// records the refusal.
func (m *Memory) defineDenied(ctx context.Context, op, scope, scopeID, statement string) *SQLFailure {
	if !m.SqlMem.IsDefineStatement(statement) || !contains(tools.PolicyOf(ctx).SqlMem.DefineDeniedScopes, scope) {
		return nil
	}
	msg := fmt.Sprintf("%s: CREATE, ALTER and DROP in the %s scope need the define permission on sqlmem:%s, which this caller does not hold", op, scope, scope)
	m.auditSql(ctx, op, scope, scopeID, statement, 0, 0, errors.New(msg))
	return newSQLFailure(SQLCodeDefineDenied, errPermission(msg,
		"Change data only (INSERT, UPDATE, DELETE), or ask an operator to create or change the table."))
}

// sqlQueryCore runs one read on the scope requested — the whole of sql_query.
func (m *Memory) sqlQueryCore(ctx context.Context, requested, statement string, rawArgs []any) (*sqlmem.QueryResult, *SQLFailure) {
	const op = "sql_query"
	scope, scopeID, err := m.resolveSqlScope(ctx, requested)
	if err != nil {
		return nil, scopeFailure(err)
	}
	if m.SqlMem == nil {
		return nil, sqlDisabledFailure()
	}
	if strings.TrimSpace(statement) == "" {
		return nil, sqlStatementFailure(op)
	}
	args, aerr := m.resolveEmbedArgs(ctx, rawArgs)
	if aerr != nil {
		m.auditSql(ctx, op, scope, scopeID, statement, 0, 0, aerr)
		return nil, sqlErrorFailure(op, aerr)
	}
	key := sqlmem.ScopeKey{Tenant: sqlScopeTenant(ctx), Scope: scope, ScopeID: scopeID}
	if f := m.guardDocumentTables(ctx, op, scope, scopeID, key, statement); f != nil {
		return nil, f
	}
	txnID := currentSqlTxnID(ctx, scope, scopeID)
	useTxn, f := m.sqlTxnRoute(ctx, op, txnID)
	if f != nil {
		return nil, f
	}
	start := time.Now()
	var res *sqlmem.QueryResult
	var qerr error
	if useTxn {
		res, qerr = m.SqlMem.QueryTxnCapped(ctx, txnID, statement, args)
	} else {
		res, qerr = m.SqlMem.QueryCapped(ctx, key, statement, args)
	}
	durMs := time.Since(start).Milliseconds()
	if qerr != nil {
		m.auditSql(ctx, op, scope, scopeID, statement, 0, durMs, qerr)
		return nil, sqlErrorFailure(op, qerr)
	}
	m.auditSql(ctx, op, scope, scopeID, statement, int64(len(res.Rows)), durMs, nil)
	return res, nil
}

// sqlExecCore runs one write on the scope requested — the whole of sql_exec.
func (m *Memory) sqlExecCore(ctx context.Context, requested, statement string, rawArgs []any) (*sqlmem.ExecResult, *SQLFailure) {
	const op = "sql_exec"
	if r, refused := memoryReadOnlyScope(ctx, op, requested); refused {
		return nil, newSQLFailure(SQLCodeReadOnly, r)
	}
	scope, scopeID, err := m.resolveSqlScope(ctx, requested)
	if err != nil {
		return nil, scopeFailure(err)
	}
	if m.SqlMem == nil {
		return nil, sqlDisabledFailure()
	}
	if strings.TrimSpace(statement) == "" {
		return nil, sqlStatementFailure(op)
	}
	if f := m.defineDenied(ctx, op, scope, scopeID, statement); f != nil {
		return nil, f
	}
	args, aerr := m.resolveEmbedArgs(ctx, rawArgs)
	if aerr != nil {
		m.auditSql(ctx, op, scope, scopeID, statement, 0, 0, aerr)
		return nil, sqlErrorFailure(op, aerr)
	}
	// Per-agent quota override wins over the manager default when > 0.
	quota := tools.PolicyOf(ctx).SqlMem.QuotaBytes
	key := sqlmem.ScopeKey{Tenant: sqlScopeTenant(ctx), Scope: scope, ScopeID: scopeID}
	if f := m.guardDocumentTables(ctx, op, scope, scopeID, key, statement); f != nil {
		return nil, f
	}
	txnID := currentSqlTxnID(ctx, scope, scopeID)
	useTxn, f := m.sqlTxnRoute(ctx, op, txnID)
	if f != nil {
		return nil, f
	}
	start := time.Now()
	var res *sqlmem.ExecResult
	var xerr error
	if useTxn {
		res, xerr = m.SqlMem.ExecTxn(ctx, txnID, statement, args, quota)
	} else {
		res, xerr = m.SqlMem.Exec(ctx, key, statement, args, quota)
	}
	durMs := time.Since(start).Milliseconds()
	if xerr != nil {
		m.auditSql(ctx, op, scope, scopeID, statement, 0, durMs, xerr)
		return nil, sqlErrorFailure(op, xerr)
	}
	m.auditSql(ctx, op, scope, scopeID, statement, res.RowsAffected, durMs, nil)
	return res, nil
}

// SQLQuery runs one read for an off-run caller (POST …/sql/{scope}/query).
// ctx carries the caller's identity and SqlMem policy (tools.OffRunIdentity,
// tools.OffRunSqlMemPolicy).
func (m *Memory) SQLQuery(ctx context.Context, scope, statement string, args []any) (*sqlmem.QueryResult, *SQLFailure) {
	return m.sqlQueryCore(ctx, scope, statement, args)
}

// SQLExec runs one write for an off-run caller (POST …/sql/{scope}/exec).
func (m *Memory) SQLExec(ctx context.Context, scope, statement string, args []any) (*sqlmem.ExecResult, *SQLFailure) {
	return m.sqlExecCore(ctx, scope, statement, args)
}

// SQLBatch runs stmts in one transaction for an off-run caller (POST
// …/sql/{scope}/batch, RFC HN §3.2). Every statement is checked as sql_query
// or sql_exec checks it before any runs; the first failure rolls the batch
// back and names its statement. A read_only batch needs only read on the
// scope; any other needs write.
func (m *Memory) SQLBatch(ctx context.Context, requested string, stmts []SQLStatement, readOnly bool) ([]sqlmem.BatchResult, *SQLFailure) {
	const op = "sql_batch"
	if !readOnly {
		if r, refused := memoryReadOnlyScope(ctx, "sql_exec", requested); refused {
			return nil, newSQLFailure(SQLCodeReadOnly, r)
		}
	}
	scope, scopeID, err := m.resolveSqlScope(ctx, requested)
	if err != nil {
		return nil, scopeFailure(err)
	}
	if m.SqlMem == nil {
		return nil, sqlDisabledFailure()
	}
	key := sqlmem.ScopeKey{Tenant: sqlScopeTenant(ctx), Scope: scope, ScopeID: scopeID}
	batch := make([]sqlmem.BatchStatement, len(stmts))
	for i, st := range stmts {
		at := func(f *SQLFailure) *SQLFailure { f.StatementIndex = i; return f }
		if strings.TrimSpace(st.Statement) == "" {
			return nil, at(sqlStatementFailure(op))
		}
		if f := m.defineDenied(ctx, op, scope, scopeID, st.Statement); f != nil {
			return nil, at(f)
		}
		args, aerr := m.resolveEmbedArgs(ctx, st.Args)
		if aerr != nil {
			m.auditSql(ctx, op, scope, scopeID, st.Statement, 0, 0, aerr)
			return nil, at(sqlErrorFailure(op, aerr))
		}
		if f := m.guardDocumentTables(ctx, op, scope, scopeID, key, st.Statement); f != nil {
			return nil, at(f)
		}
		batch[i] = sqlmem.BatchStatement{Statement: st.Statement, Args: args}
	}
	start := time.Now()
	res, berr := m.SqlMem.Batch(ctx, key, batch, readOnly, tools.PolicyOf(ctx).SqlMem.QuotaBytes)
	durMs := time.Since(start).Milliseconds()
	if berr != nil {
		idx, stmt := -1, ""
		var be *sqlmem.BatchError
		if errors.As(berr, &be) {
			idx = be.Index
			if idx >= 0 && idx < len(stmts) {
				stmt = stmts[idx].Statement
			}
		}
		m.auditSql(ctx, op, scope, scopeID, stmt, 0, durMs, berr)
		f := sqlErrorFailure(op, berr)
		f.StatementIndex = idx
		return nil, f
	}
	for i, r := range res {
		n := int64(0)
		switch {
		case r.Exec != nil:
			n = r.Exec.RowsAffected
		case r.Query != nil:
			n = int64(len(r.Query.Rows))
		}
		m.auditSql(ctx, op, scope, scopeID, stmts[i].Statement, n, durMs, nil)
	}
	return res, nil
}

// SQLSchema reads the tables of a scope for an off-run caller (GET
// …/sql/{scope}/schema). The Document tool's tables and the engine's own are
// not the caller's and are left out, as Memory SQL may not name them either.
func (m *Memory) SQLSchema(ctx context.Context, requested string) ([]SQLTable, *SQLFailure) {
	const op = "sql_schema"
	scope, scopeID, err := m.resolveSqlScope(ctx, requested)
	if err != nil {
		return nil, scopeFailure(err)
	}
	if m.SqlMem == nil {
		return nil, sqlDisabledFailure()
	}
	key := sqlmem.ScopeKey{Tenant: sqlScopeTenant(ctx), Scope: scope, ScopeID: scopeID}
	start := time.Now()
	tables, serr := m.SqlMem.Schema(ctx, key)
	durMs := time.Since(start).Milliseconds()
	if serr != nil {
		m.auditSql(ctx, op, scope, scopeID, "", 0, durMs, serr)
		return nil, sqlErrorFailure(op, serr)
	}
	out := make([]SQLTable, 0, len(tables))
	for _, t := range tables {
		name := strings.ToLower(t.Name)
		if documentTables[name] || isEngineTable(name) {
			continue
		}
		out = append(out, t)
	}
	m.auditSql(ctx, op, scope, scopeID, "", int64(len(out)), durMs, nil)
	return out, nil
}
