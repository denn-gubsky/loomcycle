package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// sqlAuditSink records every SQL audit event.
type sqlAuditSink struct {
	mu     sync.Mutex
	events []audit.Event
}

func (s *sqlAuditSink) Record(ev audit.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}

func (s *sqlAuditSink) all() []audit.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]audit.Event(nil), s.events...)
}

// sqlRouteFixture is a token-authenticated server with SQL Memory (sqlite) and
// the Memory tool wired, as the boot wires them, serving the RFC HN routes
// behind the real auth middleware.
type sqlRouteFixture struct {
	srv   *Server
	audit *sqlAuditSink
	mux   *http.ServeMux
}

const (
	sqlTokOperator = "lct_sql_operator"
	sqlTokMember   = "lct_sql_member"
	sqlTokIsolated = "lct_sql_isolated"
)

func newSQLRouteFixture(t *testing.T) *sqlRouteFixture {
	t.Helper()
	s, st := tokenAuthServer(t, "legacy-secret")
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir(), StatementTimeoutMS: 5000, MaxRows: 1000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	sink := &sqlAuditSink{}
	s.sqlMem = mgr
	s.tools = []tools.Tool{&builtin.Memory{Store: st, SqlMem: mgr, SqlAudit: sink}}
	seedToken(t, st, sqlTokOperator, "acme", "op", []string{auth.ScopeTenant}, time.Time{})
	seedToken(t, st, sqlTokMember, "acme", "mia", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, time.Time{})
	seedToken(t, st, sqlTokIsolated, "acme", "ivy", []string{auth.ScopeUser}, time.Time{})
	f := &sqlRouteFixture{srv: s, audit: sink, mux: http.NewServeMux()}
	for pattern, h := range map[string]http.HandlerFunc{
		"POST /v1/_memory/sql/{scope}/query": s.handleSQLQuery,
		"POST /v1/_memory/sql/{scope}/exec":  s.handleSQLExec,
		"POST /v1/_memory/sql/{scope}/batch": s.handleSQLBatch,
		"GET /v1/_memory/sql/{scope}/schema": s.handleSQLSchema,
	} {
		f.mux.Handle(pattern, s.authMiddleware(h))
	}
	return f
}

func (f *sqlRouteFixture) do(t *testing.T, bearer, path, body string) (int, map[string]any) {
	t.Helper()
	method := http.MethodPost
	if strings.HasSuffix(path, "/schema") {
		method = http.MethodGet
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func sqlErrCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func (f *sqlRouteFixture) mustOK(t *testing.T, bearer, path, body string) map[string]any {
	t.Helper()
	code, out := f.do(t, bearer, path, body)
	if code != http.StatusOK {
		t.Fatalf("%s %s: %d %v", path, body, code, out)
	}
	return out
}

func TestSQLRoutes_MemberReadsAndWritesTheTenantScope(t *testing.T) {
	f := newSQLRouteFixture(t)
	f.mustOK(t, sqlTokOperator, "/v1/_memory/sql/tenant/exec", `{"statement":"CREATE TABLE reg (id INTEGER PRIMARY KEY, name TEXT)"}`)
	out := f.mustOK(t, sqlTokMember, "/v1/_memory/sql/tenant/exec", `{"statement":"INSERT INTO reg (id, name) VALUES (?, ?)","args":[1,"alpha"]}`)
	if out["rows_affected"] != float64(1) {
		t.Fatalf("exec reply = %v, want rows_affected 1", out)
	}
	out = f.mustOK(t, sqlTokMember, "/v1/_memory/sql/tenant/query", `{"statement":"SELECT id, name FROM reg"}`)
	rows, _ := out["rows"].([]any)
	if len(rows) != 1 || out["truncated"] != false {
		t.Fatalf("query reply = %v", out)
	}
	if cols, _ := out["columns"].([]any); len(cols) != 2 || cols[0] != "id" {
		t.Fatalf("columns = %v", out["columns"])
	}
	// The operator's tenant table is the member's: one tenant scope.
	if row, _ := rows[0].([]any); len(row) != 2 || row[1] != "alpha" {
		t.Fatalf("row = %v", rows[0])
	}
	var last audit.Event
	for _, ev := range f.audit.all() {
		if ev.ActorSubject == "mia" {
			last = ev
		}
	}
	if last.SqlTransport != "http" || last.SqlScope != "tenant" || last.ActorTenant != "acme" {
		t.Fatalf("member's audit = %+v, want transport http, scope tenant, tenant acme", last)
	}
}

func TestSQLRoutes_IsolatedUserReachesUserScopeOnly(t *testing.T) {
	f := newSQLRouteFixture(t)
	f.mustOK(t, sqlTokIsolated, "/v1/_memory/sql/user/exec", `{"statement":"CREATE TABLE notes (body TEXT)"}`)
	f.mustOK(t, sqlTokIsolated, "/v1/_memory/sql/user/query", `{"statement":"SELECT count(*) FROM notes"}`)
	code, out := f.do(t, sqlTokIsolated, "/v1/_memory/sql/tenant/query", `{"statement":"SELECT 1"}`)
	if code != http.StatusForbidden || sqlErrCode(out) != builtin.SQLCodeScopeDenied {
		t.Fatalf("isolated tenant query: %d %v, want 403 scope_denied", code, out)
	}
}

func TestSQLRoutes_UserScopeIsTheCallersOwn(t *testing.T) {
	f := newSQLRouteFixture(t)
	f.mustOK(t, sqlTokMember, "/v1/_memory/sql/user/exec", `{"statement":"CREATE TABLE mine (x INTEGER)"}`)
	code, out := f.do(t, sqlTokIsolated, "/v1/_memory/sql/user/query", `{"statement":"SELECT x FROM mine"}`)
	if code == http.StatusOK {
		t.Fatalf("another subject read mia's user table: %v", out)
	}
}

func TestSQLRoutes_BatchRollsBackOnTheSecondStatement(t *testing.T) {
	f := newSQLRouteFixture(t)
	f.mustOK(t, sqlTokOperator, "/v1/_memory/sql/tenant/exec", `{"statement":"CREATE TABLE reg (id INTEGER PRIMARY KEY, name TEXT)"}`)
	code, out := f.do(t, sqlTokMember, "/v1/_memory/sql/tenant/batch", `{"statements":[
		{"statement":"INSERT INTO reg (id, name) VALUES (1, 'a')"},
		{"statement":"INSERT INTO reg (id, name) VALUES (1, 'dup')"}]}`)
	e, _ := out["error"].(map[string]any)
	if code != http.StatusConflict || e["code"] != builtin.SQLCodeSQLError || e["sqlstate"] != "23505" || e["statement_index"] != float64(1) {
		t.Fatalf("batch with a duplicate: %d %v, want 409 sql_error 23505 at statement 1", code, out)
	}
	out = f.mustOK(t, sqlTokMember, "/v1/_memory/sql/tenant/query", `{"statement":"SELECT count(*) FROM reg"}`)
	if rows, _ := out["rows"].([]any); rows[0].([]any)[0] != float64(0) {
		t.Fatalf("rows after the failed batch = %v, want 0", rows)
	}
	out = f.mustOK(t, sqlTokMember, "/v1/_memory/sql/tenant/batch", `{"statements":[
		{"statement":"INSERT INTO reg (id, name) VALUES (?, ?)","args":[2,"b"]},
		{"statement":"SELECT name FROM reg WHERE id = ?","args":[2]}]}`)
	res, _ := out["results"].([]any)
	if len(res) != 2 || res[0].(map[string]any)["rows_affected"] != float64(1) || res[1].(map[string]any)["rows"] == nil {
		t.Fatalf("batch results = %v", out)
	}
}

func TestSQLRoutes_UniqueViolationIsSQLError23505(t *testing.T) {
	f := newSQLRouteFixture(t)
	f.mustOK(t, sqlTokOperator, "/v1/_memory/sql/tenant/exec", `{"statement":"CREATE TABLE reg (id INTEGER PRIMARY KEY)"}`)
	f.mustOK(t, sqlTokMember, "/v1/_memory/sql/tenant/exec", `{"statement":"INSERT INTO reg VALUES (1)"}`)
	code, out := f.do(t, sqlTokMember, "/v1/_memory/sql/tenant/exec", `{"statement":"INSERT INTO reg VALUES (1)"}`)
	e, _ := out["error"].(map[string]any)
	if code != http.StatusConflict || e["code"] != builtin.SQLCodeSQLError || e["sqlstate"] != "23505" {
		t.Fatalf("duplicate insert: %d %v, want 409 sql_error 23505", code, out)
	}
	if _, has := e["statement_index"]; has {
		t.Fatalf("a single exec carries a statement_index: %v", e)
	}
}

func TestSQLRoutes_ReadOnlyBatchRefusesAWrite(t *testing.T) {
	f := newSQLRouteFixture(t)
	f.mustOK(t, sqlTokOperator, "/v1/_memory/sql/tenant/exec", `{"statement":"CREATE TABLE reg (id INTEGER)"}`)
	code, out := f.do(t, sqlTokMember, "/v1/_memory/sql/tenant/batch", `{"read_only":true,"statements":[
		{"statement":"SELECT count(*) FROM reg"},{"statement":"INSERT INTO reg VALUES (1)"}]}`)
	e, _ := out["error"].(map[string]any)
	if code != http.StatusForbidden || e["code"] != builtin.SQLCodeReadOnly || e["statement_index"] != float64(1) {
		t.Fatalf("write in a read_only batch: %d %v, want 403 read_only at statement 1", code, out)
	}
}

func TestSQLRoutes_RefusalsCarryTheirCodes(t *testing.T) {
	f := newSQLRouteFixture(t)
	for _, c := range []struct {
		path, body string
		status     int
		code       string
	}{
		{"/v1/_memory/sql/agent/query", `{"statement":"SELECT 1"}`, http.StatusNotFound, builtin.SQLCodeInvalidRequest},
		{"/v1/_memory/sql/tenant/query", `{not json`, http.StatusBadRequest, builtin.SQLCodeInvalidRequest},
		{"/v1/_memory/sql/tenant/query", `{"statement":"ATTACH 'x' AS y"}`, http.StatusBadRequest, builtin.SQLCodeInvalidStatement},
		{"/v1/_memory/sql/tenant/query", `{"statement":"DELETE FROM t"}`, http.StatusBadRequest, builtin.SQLCodeInvalidStatement},
		{"/v1/_memory/sql/tenant/query", `{"statement":""}`, http.StatusBadRequest, builtin.SQLCodeInvalidStatement},
		{"/v1/_memory/sql/tenant/query", `{"statement":"SELECT * FROM chunks"}`, http.StatusBadRequest, builtin.SQLCodeInvalidStatement},
		{"/v1/_memory/sql/tenant/query", `{"statement":"SELECT * FROM no_such_table"}`, http.StatusUnprocessableEntity, builtin.SQLCodeSQLError},
	} {
		code, out := f.do(t, sqlTokOperator, c.path, c.body)
		if code != c.status || sqlErrCode(out) != c.code {
			t.Errorf("%s %s: %d %v, want %d %s", c.path, c.body, code, out, c.status, c.code)
		}
	}
}

func TestSQLRoutes_SQLMemoryOffIs503(t *testing.T) {
	f := newSQLRouteFixture(t)
	f.srv.sqlMem = nil
	code, out := f.do(t, sqlTokOperator, "/v1/_memory/sql/tenant/query", `{"statement":"SELECT 1"}`)
	if code != http.StatusServiceUnavailable || sqlErrCode(out) != builtin.SQLCodeDisabled {
		t.Fatalf("%d %v, want 503 sqlmem_disabled", code, out)
	}
}

// aclGatedSQL serves the routes as p with p's compiled set, through the route
// table's question (aclGateHTTP), as the middleware does after the token.
func (f *sqlRouteFixture) asPrincipal(t *testing.T, p auth.Principal, path, body string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	for pattern, h := range map[string]http.HandlerFunc{
		"POST /v1/_memory/sql/{scope}/query": f.srv.handleSQLQuery,
		"POST /v1/_memory/sql/{scope}/exec":  f.srv.handleSQLExec,
		"POST /v1/_memory/sql/{scope}/batch": f.srv.handleSQLBatch,
		"GET /v1/_memory/sql/{scope}/schema": f.srv.handleSQLSchema,
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			ctx := authz.WithTransport(authz.WithMode(r.Context(), authz.ModeCompat), "http")
			ctx, ok := f.srv.aclGateHTTP(w, r.WithContext(ctx), p)
			if !ok {
				return
			}
			h(w, r.WithContext(auth.WithPrincipal(ctx, p)))
		})
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestSQLRoutes_ACLWriteDenyHoldsOnExecAndBatchNotQuery(t *testing.T) {
	f := newSQLRouteFixture(t)
	f.mustOK(t, sqlTokOperator, "/v1/_memory/sql/tenant/exec", `{"statement":"CREATE TABLE reg (id INTEGER)"}`)
	eff := memberBaselineSet(t, "acme", "mia", authz.Rule{Effect: authz.Deny, Actions: []string{"write"}, Resources: []string{"sqlmem:tenant"}})
	p := auth.Principal{TenantID: "acme", Subject: "mia", Scopes: []string{auth.ScopeRunsCreate}, Effective: eff}
	if code, out := f.asPrincipal(t, p, "/v1/_memory/sql/tenant/query", `{"statement":"SELECT count(*) FROM reg"}`); code != http.StatusOK {
		t.Fatalf("query under a write deny: %d %v, want 200", code, out)
	}
	if code, out := f.asPrincipal(t, p, "/v1/_memory/sql/tenant/exec", `{"statement":"INSERT INTO reg VALUES (1)"}`); code != http.StatusForbidden {
		t.Fatalf("exec under a write deny: %d %v, want 403", code, out)
	}
	code, out := f.asPrincipal(t, p, "/v1/_memory/sql/tenant/batch", `{"statements":[{"statement":"INSERT INTO reg VALUES (1)"}]}`)
	// The batch's write question is the one the exec route asks at the gate,
	// so its refusal is the gate's flat acl_denied body, not the SQL handler's
	// nested one: a client sees one shape for one missing permission.
	if code != http.StatusForbidden || out["code"] != "acl_denied" || out["action"] != "write" ||
		out["resource"] != "sqlmem:tenant" || sqlErrCode(out) != "" {
		t.Fatalf("batch under a write deny: %d %v, want 403 flat acl_denied write sqlmem:tenant", code, out)
	}
	if code, out := f.asPrincipal(t, p, "/v1/_memory/sql/tenant/batch", `{"read_only":true,"statements":[{"statement":"SELECT 1"}]}`); code != http.StatusOK {
		t.Fatalf("read_only batch under a write deny: %d %v, want 200", code, out)
	}
	// A read deny drops the scope whole, at the gate.
	eff = memberBaselineSet(t, "acme", "mia", authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"sqlmem:tenant"}})
	p.Effective = eff
	if code, out := f.asPrincipal(t, p, "/v1/_memory/sql/tenant/query", `{"statement":"SELECT 1"}`); code != http.StatusForbidden {
		t.Fatalf("query under a read deny: %d %v, want 403", code, out)
	}
}

func TestSQLValueForWire_MapsByColumnType(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 2*3600))
	for _, c := range []struct {
		v    any
		typ  string
		want string
	}{
		{int64(9007199254740993), "INT8", `"9007199254740993"`},
		{int64(9007199254740993), "BIGINT", `"9007199254740993"`},
		{int64(42), "INT4", `42`},
		{int64(42), "INTEGER", `42`},
		{"1.50", "NUMERIC", `"1.50"`},
		{1.5, "NUMERIC", `"1.5"`},
		{1.5, "FLOAT8", `1.5`},
		{ts, "TIMESTAMPTZ", `"2026-01-02T01:04:05Z"`},
		{time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), "DATE", `"2026-01-02"`},
		{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "TIMESTAMP", `"2026-01-02T03:04:05"`},
		{`{"a": 1}`, "JSONB", `{"a":1}`},
		{`not json`, "JSON", `"not json"`},
		{"\x00\xff", "BYTEA", `"AP8="`},
		{"\x00\xff", "BLOB", `"AP8="`},
		{"hi", "TEXT", `"hi"`},
		{nil, "TEXT", `null`},
		{true, "BOOL", `true`},
	} {
		b, err := json.Marshal(builtin.SQLValueForWire(c.v, c.typ))
		if err != nil || string(b) != c.want {
			t.Errorf("SQLValueForWire(%#v, %s) = %s (%v), want %s", c.v, c.typ, b, err, c.want)
		}
	}
}

func TestSQLArgs_IntegersBindExactly(t *testing.T) {
	var body sqlStatementBody
	dec := json.NewDecoder(strings.NewReader(`{"statement":"x","args":[9007199254740993, 1.5, "s", null, true]}`))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		t.Fatal(err)
	}
	got := sqlArgs(body.Args)
	if got[0] != int64(9007199254740993) || got[1] != 1.5 || got[2] != "s" || got[3] != nil || got[4] != true {
		t.Fatalf("sqlArgs = %#v", got)
	}
}

func TestSQLRoutes_DefineIsTheOperatorsOnTheTenantScope(t *testing.T) {
	f := newSQLRouteFixture(t)
	code, out := f.do(t, sqlTokMember, "/v1/_memory/sql/tenant/exec", `{"statement":"CREATE TABLE reg (id INTEGER)"}`)
	if code != http.StatusForbidden || sqlErrCode(out) != builtin.SQLCodeDefineDenied {
		t.Fatalf("member CREATE on tenant: %d %v, want 403 define_denied", code, out)
	}
	f.mustOK(t, sqlTokOperator, "/v1/_memory/sql/tenant/exec", `{"statement":"CREATE TABLE reg (id INTEGER)"}`)
	code, out = f.do(t, sqlTokMember, "/v1/_memory/sql/tenant/batch", `{"statements":[
		{"statement":"INSERT INTO reg VALUES (1)"},{"statement":"DROP TABLE reg"}]}`)
	e, _ := out["error"].(map[string]any)
	if code != http.StatusForbidden || e["code"] != builtin.SQLCodeDefineDenied || e["statement_index"] != float64(1) {
		t.Fatalf("member DROP in a batch: %d %v, want 403 define_denied at statement 1", code, out)
	}
	f.mustOK(t, sqlTokMember, "/v1/_memory/sql/user/exec", `{"statement":"CREATE TABLE mine (x INTEGER)"}`)
	f.mustOK(t, sqlTokIsolated, "/v1/_memory/sql/user/exec", `{"statement":"CREATE TABLE mine (x INTEGER)"}`)
}

func TestSQLRoutes_SchemaListsTheScopesTables(t *testing.T) {
	f := newSQLRouteFixture(t)
	out := f.mustOK(t, sqlTokMember, "/v1/_memory/sql/tenant/schema", "")
	if tables, _ := out["tables"].([]any); tables == nil || len(tables) != 0 {
		t.Fatalf("schema of an unwritten scope = %v, want an empty list", out)
	}
	f.mustOK(t, sqlTokOperator, "/v1/_memory/sql/tenant/exec", `{"statement":"CREATE TABLE reg (id INTEGER PRIMARY KEY, name TEXT NOT NULL)"}`)
	f.mustOK(t, sqlTokOperator, "/v1/_memory/sql/tenant/exec", `{"statement":"CREATE UNIQUE INDEX reg_name ON reg (name)"}`)
	out = f.mustOK(t, sqlTokMember, "/v1/_memory/sql/tenant/schema", "")
	tables, _ := out["tables"].([]any)
	if len(tables) != 1 {
		t.Fatalf("tables = %v", out)
	}
	reg := tables[0].(map[string]any)
	cols, _ := reg["columns"].([]any)
	idx, _ := reg["indexes"].([]any)
	if reg["name"] != "reg" || len(cols) != 2 || len(idx) < 1 {
		t.Fatalf("reg = %v", reg)
	}
	name := cols[1].(map[string]any)
	if name["name"] != "name" || name["nullable"] != false || name["type"] != "TEXT" {
		t.Fatalf("name column = %v, want TEXT, not nullable", name)
	}
	if id := cols[0].(map[string]any); id["primary_key"] != true || id["nullable"] != true {
		t.Fatalf("id column = %v", id)
	}
}

func TestSQLRoutes_AppTokenNeedsItsClientsSqlScopes(t *testing.T) {
	f := newSQLRouteFixture(t)
	f.mustOK(t, sqlTokOperator, "/v1/_memory/sql/tenant/exec", `{"statement":"CREATE TABLE reg (id INTEGER)"}`)
	app := auth.Principal{TenantID: "acme", Subject: "mia", Scopes: []string{auth.ScopeRunsCreate}, OAuthClient: "panel"}
	code, out := f.asPrincipal(t, app, "/v1/_memory/sql/tenant/query", `{"statement":"SELECT count(*) FROM reg"}`)
	if code != http.StatusForbidden || sqlErrCode(out) != builtin.SQLCodeScopeDenied {
		t.Fatalf("app token with no sql_scopes: %d %v, want 403 scope_denied", code, out)
	}
	app.Restrictions = auth.Restrictions{SqlScopes: []string{"tenant"}}
	if code, out := f.asPrincipal(t, app, "/v1/_memory/sql/tenant/query", `{"statement":"SELECT count(*) FROM reg"}`); code != http.StatusOK {
		t.Fatalf("app token listing tenant: %d %v, want 200", code, out)
	}
	if code, out := f.asPrincipal(t, app, "/v1/_memory/sql/user/query", `{"statement":"SELECT 1"}`); code != http.StatusForbidden {
		t.Fatalf("app token on an unlisted scope: %d %v, want 403", code, out)
	}
	// A personal token is unaffected.
	personal := auth.Principal{TenantID: "acme", Subject: "mia", Scopes: []string{auth.ScopeRunsCreate}}
	if code, out := f.asPrincipal(t, personal, "/v1/_memory/sql/user/query", `{"statement":"SELECT 1"}`); code != http.StatusOK {
		t.Fatalf("personal token: %d %v, want 200", code, out)
	}
}

func TestRunDefineDeniedScopes_OnlyBehindTheSwitch(t *testing.T) {
	f := newSQLRouteFixture(t)
	ctx := auth.WithPrincipal(authz.WithMode(t.Context(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "mia", Scopes: []string{auth.ScopeRunsCreate}})
	scopes := []string{"agent", "user", "tenant"}
	if got := f.srv.runDefineDeniedScopes(ctx, nil, scopes); got != nil {
		t.Fatalf("switch off = %v, want none (runs define as before)", got)
	}
	f.srv.cfg().Storage.SqlMemDefineInRuns = true
	if got := f.srv.runDefineDeniedScopes(ctx, nil, scopes); len(got) != 1 || got[0] != "tenant" {
		t.Fatalf("switch on, member = %v, want [tenant]", got)
	}
	op := auth.WithPrincipal(authz.WithMode(t.Context(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}})
	if got := f.srv.runDefineDeniedScopes(op, nil, scopes); got != nil {
		t.Fatalf("switch on, operator = %v, want none", got)
	}
}
