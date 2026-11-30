package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// sqlmem_routes.go — RFC HN: SQL Memory from an application, off any run, as
// the signed-in person.
//
//	POST /v1/_memory/sql/{scope}/query   {statement, args?}              → {columns, rows, truncated}
//	POST /v1/_memory/sql/{scope}/exec    {statement, args?}              → {rows_affected}
//	POST /v1/_memory/sql/{scope}/batch   {statements:[…], read_only?}    → {results:[…]}
//	GET  /v1/_memory/sql/{scope}/schema                                  → {tables:[…]} (sqlmem_schema_route.go)
//
// {scope} is user (the caller's own) or tenant (its token's). Nothing on the
// wire names a tenant or a scope id. The route table asks `read` or `write
// sqlmem:{scope}` before the handler runs; the handler builds the ctx the MCP
// plane builds (tools.OffRunIdentity + tools.OffRunSqlMemPolicy) and calls
// the Memory tool's own SQL path (builtin.Memory.SQL*), so the validator,
// limits, quota, document-table guard and audit are the ones a run gets.
// Values are mapped by column type here and only here (sqlValueForWire); the
// Memory tool's output is unchanged (D6).

// sqlRouteMaxRequestBytes bounds a request body: a batch of the maximum
// statement count, each with its arguments, fits well inside it.
const sqlRouteMaxRequestBytes = 8 << 20

// sqlRouteScope reports a scope the routes serve (D2: agent is deferred).
func sqlRouteScope(scope string) bool { return scope == "user" || scope == "tenant" }

type sqlStatementBody struct {
	Statement string `json:"statement"`
	Args      []any  `json:"args,omitempty"`
}

type sqlBatchBody struct {
	Statements []sqlStatementBody `json:"statements"`
	ReadOnly   bool               `json:"read_only,omitempty"`
}

// sqlErrorBody is the routes' error envelope (RFC HN §3.5).
type sqlErrorBody struct {
	Error sqlErrorDetail `json:"error"`
}

type sqlErrorDetail struct {
	Code           string `json:"code"`
	Message        string `json:"message"`
	SQLState       string `json:"sqlstate,omitempty"`
	StatementIndex *int   `json:"statement_index,omitempty"`
}

func writeSQLError(w http.ResponseWriter, status int, code, msg string) {
	writeJSONErrorBody(w, status, sqlErrorBody{Error: sqlErrorDetail{Code: code, Message: msg}})
}

// sqlFailureStatus is the HTTP status of a failure code (§3.5).
func sqlFailureStatus(f *builtin.SQLFailure) int {
	switch f.Code {
	case builtin.SQLCodeInvalidRequest, builtin.SQLCodeInvalidStatement:
		return http.StatusBadRequest
	case builtin.SQLCodeScopeDenied, builtin.SQLCodeDefineDenied, builtin.SQLCodeReadOnly:
		return http.StatusForbidden
	case builtin.SQLCodeQuotaExceeded:
		return http.StatusRequestEntityTooLarge
	case builtin.SQLCodeTimeout:
		return http.StatusGatewayTimeout
	case builtin.SQLCodeDisabled:
		return http.StatusServiceUnavailable
	}
	if f.SQLState == "23505" {
		return http.StatusConflict
	}
	return http.StatusUnprocessableEntity
}

func writeSQLFailure(w http.ResponseWriter, f *builtin.SQLFailure) {
	d := sqlErrorDetail{Code: f.Code, Message: f.Result.Text, SQLState: f.SQLState}
	if f.StatementIndex >= 0 {
		idx := f.StatementIndex
		d.StatementIndex = &idx
	}
	writeJSONErrorBody(w, sqlFailureStatus(f), sqlErrorBody{Error: d})
}

// sqlMemoryTool is the server's Memory tool, through which every SQL Memory
// call runs, or nil when SQL Memory is off or the tool is not registered.
func (s *Server) sqlMemoryTool() *builtin.Memory {
	if s.sqlMem == nil {
		return nil
	}
	for _, t := range s.tools {
		if m, ok := t.(*builtin.Memory); ok && m.SqlMem != nil {
			return m
		}
	}
	return nil
}

// sqlRouteCtx is the ctx a SQL Memory route calls the Memory tool under: the
// caller's own identity and tier, and the off-run SQL grant narrowed by its
// access rules — what the MCP plane builds for the same caller. No principal
// (open mode) or one with no subject is the operator under the synthetic
// HTTP identity, as on the other off-run routes.
func sqlRouteCtx(ctx context.Context) context.Context {
	p, ok := auth.PrincipalFromContext(ctx)
	if ok && p.Subject != "" {
		ctx = tools.WithRunIdentity(ctx, tools.OffRunIdentity(p, substrateAdminAgentID))
	} else {
		ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{
			UserID:   substrateAdminUserID,
			AgentID:  substrateAdminAgentID,
			TenantID: p.TenantID,
		})
	}
	ctx = tools.WithCallerTier(ctx, tools.TierForPrincipal(p, ok, p.TenantID))
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.SqlMem = tools.OffRunSqlMemPolicy(ctx, p, ok)
	})
}

// sqlRouteEnter is what every SQL route does first: the scope must be one the
// routes serve and SQL Memory must be on. It returns the tool and the ctx to
// call it under, or false after writing the refusal.
func (s *Server) sqlRouteEnter(w http.ResponseWriter, r *http.Request) (*builtin.Memory, context.Context, string, bool) {
	scope := r.PathValue("scope")
	if !sqlRouteScope(scope) {
		writeSQLError(w, http.StatusNotFound, builtin.SQLCodeInvalidRequest, "scope must be user or tenant")
		return nil, nil, "", false
	}
	// An app's token reaches SQL only on the scopes its client lists (RFC HN
	// §3.4, default none); any other token as its restrictions say.
	if p, ok := auth.PrincipalFromContext(r.Context()); ok && !p.Restrictions.SqlScopeAllowed(p.OAuthClient, scope) {
		writeSQLError(w, http.StatusForbidden, builtin.SQLCodeScopeDenied,
			"this token may not use SQL Memory scope "+scope+" (an app's client must list it in restrictions.sql_scopes)")
		return nil, nil, "", false
	}
	mem := s.sqlMemoryTool()
	if mem == nil {
		writeSQLError(w, http.StatusServiceUnavailable, builtin.SQLCodeDisabled, "SQL Memory is not enabled on this server")
		return nil, nil, "", false
	}
	return mem, sqlRouteCtx(r.Context()), scope, true
}

// decodeSQLBody reads a JSON body. Numbers stay exact: an integer argument is
// bound as an int64 (a float64 would round an id above 2^53), any other number
// as a float64.
func decodeSQLBody(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, sqlRouteMaxRequestBytes))
	dec.UseNumber()
	if err := dec.Decode(into); err != nil {
		writeSQLError(w, http.StatusBadRequest, builtin.SQLCodeInvalidRequest, "request body must be valid JSON: "+err.Error())
		return false
	}
	return true
}

// sqlArgs converts decoded json.Number arguments to the values a driver
// binds. Other values (strings, booleans, null, an {"$embed": …} object) pass
// through as decoded.
func sqlArgs(in []any) []any {
	if len(in) == 0 {
		return in
	}
	out := make([]any, len(in))
	for i, a := range in {
		n, ok := a.(json.Number)
		if !ok {
			out[i] = a
			continue
		}
		if v, err := strconv.ParseInt(string(n), 10, 64); err == nil {
			out[i] = v
		} else if f, err := n.Float64(); err == nil {
			out[i] = f
		} else {
			out[i] = string(n)
		}
	}
	return out
}

// sqlWireRows maps every value of a result for the wire (sqlValueForWire).
func sqlWireRows(res *sqlmem.QueryResult) [][]any {
	rows := make([][]any, len(res.Rows))
	for i, row := range res.Rows {
		out := make([]any, len(row))
		for j, v := range row {
			typ := ""
			if j < len(res.ColumnTypes) {
				typ = res.ColumnTypes[j]
			}
			out[j] = sqlValueForWire(v, typ)
		}
		rows[i] = out
	}
	return rows
}

// sqlValueForWire maps one value so every client reads the same JSON (RFC HN
// §3.7): a 64-bit integer column and a numeric as a string (a JavaScript
// number rounds past 2^53 and a numeric past its float), timestamps and dates
// as ISO-8601, JSON parsed, bytes as base64. A value of a type not named here
// is sent as the driver returned it.
//
// The type is the column's database type name. On SQLite that is the declared
// type, so an INTEGER column (and an expression, which has none) stays a JSON
// number: assumed to hold ids and counts well inside 2^53. Declare BIGINT for
// a column that may not.
func sqlValueForWire(v any, typ string) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int64:
		if typ == "INT8" || typ == "BIGINT" {
			return strconv.FormatInt(x, 10)
		}
		return x
	case float64:
		switch {
		case typ == "NUMERIC" || typ == "DECIMAL":
			return strconv.FormatFloat(x, 'f', -1, 64)
		case math.IsNaN(x) || math.IsInf(x, 0):
			return strconv.FormatFloat(x, 'g', -1, 64) // not representable in JSON
		}
		return x
	case time.Time:
		switch typ {
		case "DATE":
			return x.Format(time.DateOnly)
		case "TIMESTAMP":
			return x.Format("2006-01-02T15:04:05.999999999")
		}
		return x.UTC().Format(time.RFC3339Nano)
	case string:
		switch typ {
		case "JSON", "JSONB":
			if json.Valid([]byte(x)) {
				return json.RawMessage(x)
			}
		case "BYTEA", "BLOB":
			return base64.StdEncoding.EncodeToString([]byte(x))
		}
		return x
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	}
	return v
}

type sqlQueryWire struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated"`
}

type sqlExecWire struct {
	RowsAffected int64 `json:"rows_affected"`
}

func sqlQueryReply(res *sqlmem.QueryResult) sqlQueryWire {
	cols := res.Columns
	if cols == nil {
		cols = []string{}
	}
	return sqlQueryWire{Columns: cols, Rows: sqlWireRows(res), Truncated: res.Truncated}
}

// writeSQLReply writes a 200 with body, marshalled before the status goes out
// so a value the encoder refuses is a 500, not a truncated 200.
func writeSQLReply(w http.ResponseWriter, body any) {
	b, err := json.Marshal(body)
	if err != nil {
		slog.Warn("sqlmem route: encode reply failed", "err", err)
		writeSQLError(w, http.StatusInternalServerError, builtin.SQLCodeSQLError, "the result could not be encoded")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// handleSQLQuery serves POST /v1/_memory/sql/{scope}/query.
func (s *Server) handleSQLQuery(w http.ResponseWriter, r *http.Request) {
	mem, ctx, scope, ok := s.sqlRouteEnter(w, r)
	if !ok {
		return
	}
	var body sqlStatementBody
	if !decodeSQLBody(w, r, &body) {
		return
	}
	res, f := mem.SQLQuery(ctx, scope, body.Statement, sqlArgs(body.Args))
	if f != nil {
		writeSQLFailure(w, f)
		return
	}
	writeSQLReply(w, sqlQueryReply(res))
}

// handleSQLExec serves POST /v1/_memory/sql/{scope}/exec.
func (s *Server) handleSQLExec(w http.ResponseWriter, r *http.Request) {
	mem, ctx, scope, ok := s.sqlRouteEnter(w, r)
	if !ok {
		return
	}
	var body sqlStatementBody
	if !decodeSQLBody(w, r, &body) {
		return
	}
	res, f := mem.SQLExec(ctx, scope, body.Statement, sqlArgs(body.Args))
	if f != nil {
		writeSQLFailure(w, f)
		return
	}
	writeSQLReply(w, sqlExecWire{RowsAffected: res.RowsAffected})
}

// handleSQLBatch serves POST /v1/_memory/sql/{scope}/batch. The route asked
// `read`; a batch that is not read_only needs `write` too, asked here because
// only the body says which (RFC HN §3.1).
func (s *Server) handleSQLBatch(w http.ResponseWriter, r *http.Request) {
	mem, ctx, scope, ok := s.sqlRouteEnter(w, r)
	if !ok {
		return
	}
	var body sqlBatchBody
	if !decodeSQLBody(w, r, &body) {
		return
	}
	if !body.ReadOnly && !s.sqlWriteAllowed(w, r, scope) {
		return
	}
	stmts := make([]builtin.SQLStatement, len(body.Statements))
	for i, st := range body.Statements {
		stmts[i] = builtin.SQLStatement{Statement: st.Statement, Args: sqlArgs(st.Args)}
	}
	res, f := mem.SQLBatch(ctx, scope, stmts, body.ReadOnly)
	if f != nil {
		writeSQLFailure(w, f)
		return
	}
	out := make([]any, len(res))
	for i, br := range res {
		if br.Query != nil {
			out[i] = sqlQueryReply(br.Query)
			continue
		}
		var n int64
		if br.Exec != nil {
			n = br.Exec.RowsAffected
		}
		out[i] = sqlExecWire{RowsAffected: n}
	}
	writeSQLReply(w, struct {
		Results []any `json:"results"`
	}{out})
}

// sqlWriteAllowed asks `write sqlmem:{scope}` of the caller, the question the
// exec route asks at the gate, and answers a refusal the way the gate does:
// the flat acl_denied (or acl_unavailable) body, not the SQL handler's nested
// one. A client then sees one shape for one missing permission, whether the
// route or the batch asked it.
func (s *Server) sqlWriteAllowed(w http.ResponseWriter, r *http.Request, scope string) bool {
	err := s.connectorAsk(r.Context(), authz.Surface{Action: "write", Type: "sqlmem", Name: scope})
	if err == nil {
		return true
	}
	var denied *errACLDenied
	switch {
	case errors.As(err, &denied) && denied.unavailable:
		writeACLReply(w, aclFail(http.StatusServiceUnavailable, "acl_unavailable", "access control could not be evaluated; retry"))
	case errors.As(err, &denied):
		writeACLDenied(w, denied.surface, denied.decision)
	default:
		writeSQLError(w, http.StatusForbidden, builtin.SQLCodeScopeDenied, err.Error())
	}
	return false
}
