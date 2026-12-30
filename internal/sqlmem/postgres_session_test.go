package sqlmem

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// Advisory locks and large objects are shared by the whole database: an agent's
// SQL may use neither (2026-12-30 review, D1 and D2). The names are refused by
// the validator, a superuser revokes them from the scope roles, and what a
// function body builds as text and runs does not outlive the operation.

func TestValidatePostgres_DeniesAdvisoryLocksAndLargeObjects(t *testing.T) {
	denied := []struct {
		stmt     string
		readOnly bool
	}{
		{`SELECT pg_advisory_lock(g) FROM generate_series(1, 10000000) g`, true},
		{`SELECT pg_advisory_xact_lock(1, 2)`, true},
		{`SELECT pg_advisory_lock_shared(1)`, true},
		{`SELECT pg_try_advisory_lock(1)`, true},
		{`SELECT pg_try_advisory_xact_lock_shared(1)`, true},
		{`SELECT pg_advisory_unlock_all()`, true},
		{`SELECT PG_Advisory_Lock (1)`, true},
		{`SELECT "pg_advisory_lock"(1)`, true},
		{`SELECT pg_catalog.pg_advisory_lock(1)`, true},
		{`SELECT "pg_catalog"."pg_advisory_lock"(1)`, true},
		{`SELECT pg_advisory_lock/**/(1)`, true},
		{`INSERT INTO t SELECT pg_advisory_lock(1)`, false},
		{`CREATE TABLE t (x INT DEFAULT lo_creat(-1))`, false},
		{`SELECT lo_create(0)`, true},
		{`SELECT lo_creat(-1)`, true},
		{`SELECT lowrite(lo_open(1, 131072), 'x')`, true},
		{`SELECT lo_open(1, 131072)`, true},
		{`SELECT loread(0, 10)`, true},
		{`SELECT lo_truncate64(0, 10)`, true},
		{`SELECT lo_unlink(1)`, true},
		{`SELECT "pg_catalog"."lo_create"(0)`, true},
		{`INSERT INTO t SELECT lo_from_bytea(0, 'x')`, false},
		// Attribute notation: (x).f runs f(x), with no parenthesis after f.
		{`SELECT (1::bigint).pg_advisory_lock`, true},
		{`SELECT g.pg_advisory_lock FROM generate_series(1::bigint, 10000000) g`, true},
		{`SELECT (g) . /* c */ "pg_try_advisory_lock" FROM generate_series(1::bigint, 9) g`, true},
		{`CREATE TABLE t AS SELECT (0::oid)."lo_create"`, false},
		{`SELECT ('/etc/passwd'::text).pg_read_file`, true},
		{`SELECT ('/'::text)."pg_ls_dir"`, true},
		{`SELECT ('/etc/passwd'::text).lo_import`, true},
		{`SELECT ('SELECT 1'::text).dblink_exec`, true},
		{`SELECT (x).set_config FROM t`, true},
		{`CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS $$ BEGIN PERFORM (1::bigint).pg_advisory_lock; END $$`, false},
		{`CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS $$ BEGIN PERFORM (1::bigint)./**/pg_advisory_lock; END $$`, false},
		{`CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_lock/**/(1); END $$`, false},
		// SQL given as text to a function that runs it.
		{`SELECT query_to_xml('SELECT pg_advisory_lock(1)', true, false, '')`, true},
		{`SELECT "query_to_xml_and_xmlschema"('SELECT 1', true, false, '')`, true},
		{`SELECT table_to_xml('t', true, false, '')`, true},
		{`SELECT * FROM ts_stat('SELECT to_tsvector(pg_advisory_lock(1)::text)')`, true},
		{`SELECT ('SELECT to_tsvector(pg_advisory_lock(1)::text)'::text).ts_stat`, true},
		{`SELECT ts_rewrite('a'::tsquery, 'SELECT 1')`, true},
		{`CREATE OPERATOR ### (FUNCTION = ts_rewrite, LEFTARG = tsquery, RIGHTARG = text)`, false},
		{`CREATE FUNCTION f() RETURNS xml LANGUAGE sql AS $$ SELECT query_to_xml('SELECT 1', true, false, '') $$`, false},
		// An operator or aggregate names its function without calling it.
		{`CREATE OPERATOR @@@ (FUNCTION = lo_creat, RIGHTARG = int)`, false},
		{`CREATE OPERATOR @@@ (PROCEDURE = "pg_catalog"."pg_advisory_unlock", RIGHTARG = bigint)`, false},
		{`CREATE AGGREGATE a (bigint) (SFUNC = pg_try_advisory_lock, STYPE = bigint)`, false},
		// A routine's body is code, not data.
		{`CREATE FUNCTION f() RETURNS void LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_lock(1); END $$`, false},
		{`CREATE OR REPLACE FUNCTION f() RETURNS oid LANGUAGE sql AS 'SELECT lo_create(0)'`, false},
	}
	for _, tc := range denied {
		err := validateStatementForDialect(tc.stmt, tc.readOnly, dialectPostgres)
		var refused *ErrStatement
		if !errors.As(err, &refused) {
			t.Errorf("%s: err = %v, want a refusal", tc.stmt, err)
		}
	}
	allowed := []struct {
		stmt     string
		readOnly bool
	}{
		{`INSERT INTO notes VALUES (1, 'see pg_advisory_lock(1) and lo_create(0)')`, false},
		{`SELECT lo_open, ts_stat, pg_advisory_lock_note FROM notes`, true},
		{`CREATE FUNCTION f(a INT) RETURNS INT LANGUAGE sql AS $$ SELECT a + 1 $$`, false},
		{`CREATE OPERATOR @@@ (FUNCTION = mine, RIGHTARG = int)`, false},
	}
	for _, tc := range allowed {
		if err := validateStatementForDialect(tc.stmt, tc.readOnly, dialectPostgres); err != nil {
			t.Errorf("%s: refused (%v), want allowed", tc.stmt, err)
		}
	}
}

func TestPostgres_AgentAdvisoryLockAndLargeObjectAreRefused(t *testing.T) {
	m, _ := pgTestManager(t, Config{})
	ctx := context.Background()
	key := agentKey("t1", "locker")
	var refused *ErrStatement
	for _, stmt := range []string{`SELECT pg_advisory_lock(1)::text`, `SELECT lo_create(0)`, `SELECT (1::bigint).pg_advisory_lock`} {
		if _, err := m.QueryCapped(ctx, key, stmt, nil); !errors.As(err, &refused) {
			t.Errorf("query %s: err = %v, want a refusal", stmt, err)
		}
	}
	if _, err := m.Exec(ctx, key, `CREATE TABLE t AS SELECT lo_create(0) AS id`, nil, 0); !errors.As(err, &refused) {
		t.Errorf("exec lo_create: err = %v, want a refusal", err)
	}
}

// SQL given as text reaches what the statement itself may not name. Each of these
// ran on Postgres before it was refused. The document plane's raw read
// (Document query_chunks) takes the plain path when it has no shadow views.
func TestPostgres_SQLGivenAsTextIsRefused(t *testing.T) {
	m, raw := pgTestManager(t, Config{})
	ctx := context.Background()
	key := agentKey("t1", "texter")
	if _, err := m.DocPlane().Exec(ctx, key, `CREATE TABLE chunks (id TEXT PRIMARY KEY)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	var refused *ErrStatement
	for _, stmt := range []string{
		`SELECT query_to_xml('SELECT pg_advisory_xact_lock(740001)', true, false, '')::text`,
		`SELECT (('SELECT to_tsvector(pg_advisory_xact_lock(740001)::text)'::text).ts_stat)::text`,
		`SELECT ts_rewrite('a'::tsquery, 'SELECT ''a''::tsquery, (pg_advisory_xact_lock(740001)::text || ''b'')::tsquery')::text`,
	} {
		if _, err := raw.ExecContext(ctx, stmt); err != nil {
			t.Errorf("%s does not run on this server, so it proves nothing: %v", stmt, err)
		}
		if _, err := m.QueryCapped(ctx, key, stmt, nil); !errors.As(err, &refused) {
			t.Errorf("agent plane: %s: err = %v, want a refusal", stmt, err)
		}
		if _, err := m.DocPlane().QueryCappedShadowed(ctx, key, stmt, nil); !errors.As(err, &refused) {
			t.Errorf("document plane, no shadow views: %s: err = %v, want a refusal", stmt, err)
		}
	}
	if _, err := m.Exec(ctx, key, `CREATE OPERATOR ### (FUNCTION = ts_rewrite, LEFTARG = tsquery, RIGHTARG = text)`, nil, 0); !errors.As(err, &refused) {
		t.Errorf("operator over ts_rewrite: err = %v, want a refusal", err)
	}
}

// evade creates functions that reach what the validator refuses by building
// the call as text: hold(k) takes a session advisory lock, big() makes a large
// object, and raise_mem() changes a session setting.
func evade(t *testing.T, m *Manager, key ScopeKey) {
	t.Helper()
	for _, stmt := range []string{
		`CREATE FUNCTION hold(k bigint) RETURNS int LANGUAGE plpgsql AS $$ BEGIN EXECUTE 'SELECT pg_adv' || 'isory_lock(' || k || ')'; RETURN 1; END $$`,
		`CREATE FUNCTION big() RETURNS int LANGUAGE plpgsql AS $$ BEGIN EXECUTE 'SELECT lo_cre' || 'ate(0)'; RETURN 1; END $$`,
		`CREATE FUNCTION raise_mem() RETURNS int LANGUAGE plpgsql AS $$ BEGIN EXECUTE 'SET work_mem = ''64MB'''; RETURN 1; END $$`,
	} {
		if _, err := m.Exec(context.Background(), key, stmt, nil, 0); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func heldLocks(t *testing.T, raw *sql.DB, k int) int {
	t.Helper()
	var n int
	if err := raw.QueryRow(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND objid::bigint = $1`, k).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A session lock and a session setting survive the end of a transaction, and
// the pool keeps the connection: neither may reach the next statement.
func TestPostgres_AgentSessionStateEndsWithTheOperation(t *testing.T) {
	m, raw := pgTestManager(t, Config{})
	ctx := context.Background()
	key := agentKey("t1", "holder")
	evade(t, m, key)

	setting := func() string {
		res, err := m.QueryCapped(ctx, key, `SELECT current_setting('work_mem')`, nil)
		if err != nil {
			t.Fatalf("read work_mem: %v", err)
		}
		return fmt.Sprint(res.Rows[0][0])
	}
	want := setting()

	if _, err := m.QueryCapped(ctx, key, `SELECT hold(730001)`, nil); err != nil {
		t.Fatalf("query: %v", err)
	}
	if n := heldLocks(t, raw, 730001); n != 0 {
		t.Errorf("%d advisory locks held after a query, want 0", n)
	}
	// A setting is kept by a commit, so it takes a write.
	if _, err := m.Exec(ctx, key, `CREATE TABLE mem AS SELECT raise_mem() AS x`, nil, 0); err != nil {
		t.Fatalf("exec: %v", err)
	}
	if got := setting(); got != want {
		t.Errorf("work_mem after a write that changed it = %s, want %s", got, want)
	}

	if _, err := m.Exec(ctx, key, `CREATE TABLE t AS SELECT hold(730002) AS x`, nil, 0); err != nil {
		t.Fatalf("exec: %v", err)
	}
	if n := heldLocks(t, raw, 730002); n != 0 {
		t.Errorf("%d advisory locks held after an exec, want 0", n)
	}

	if _, err := m.BeginTxn(ctx, "txn-hold", "root-hold", key); err != nil {
		t.Fatal(err)
	}
	if _, err := m.QueryTxn(ctx, "txn-hold", `SELECT hold(730003)`, nil); err != nil {
		t.Fatalf("query in a transaction: %v", err)
	}
	if _, err := m.CommitTxn("txn-hold"); err != nil {
		t.Fatal(err)
	}
	if n := heldLocks(t, raw, 730003); n != 0 {
		t.Errorf("%d advisory locks held after a transaction, want 0", n)
	}
}

// Large objects sit in no schema, so dropping the scope's schemas leaves them,
// and Postgres refuses to drop a role that owns one.
func TestPostgres_DropScopeRemovesTheScopesLargeObjects(t *testing.T) {
	m, raw := pgTestManager(t, Config{})
	ctx := context.Background()
	key := agentKey("t1", "hoarder")
	evade(t, m, key)
	if _, err := m.Exec(ctx, key, `CREATE TABLE t AS SELECT big() AS x FROM generate_series(1, 3)`, nil, 0); err != nil {
		t.Fatal(err)
	}
	_, role, err := pgScopeNames(key)
	if err != nil {
		t.Fatal(err)
	}
	var oid, n int64
	if err := raw.QueryRow(`SELECT oid::bigint FROM pg_roles WHERE rolname = $1`, role).Scan(&oid); err != nil {
		t.Fatal(err)
	}
	owned := func() int64 {
		if err := raw.QueryRow(`SELECT count(*) FROM pg_largeobject_metadata WHERE lomowner::bigint = $1`, oid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if owned() != 3 {
		t.Fatalf("staged %d large objects, want 3", n)
	}
	if removed, err := m.DropScope(ctx, key); err != nil || !removed {
		t.Fatalf("DropScope = %v, %v", removed, err)
	}
	if owned() != 0 {
		t.Errorf("%d large objects left after DropScope, want 0", n)
	}
	if err := raw.QueryRow(`SELECT count(*) FROM pg_roles WHERE rolname = $1`, role).Scan(&n); err != nil || n != 0 {
		t.Errorf("scope role after DropScope: %d (%v), want gone", n, err)
	}
}

// superuserDSN is LOOMCYCLE_TEST_PG_DSN pointed at another database.
func superuserDSN(t *testing.T, name string) string {
	t.Helper()
	_ = superuserOn(t, name).Close() // skips without a superuser
	u, err := url.Parse(os.Getenv("LOOMCYCLE_TEST_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

func hasWarning(m *Manager, want string) bool {
	for _, w := range m.Warnings() {
		if w == want {
			return true
		}
	}
	return false
}

// checkScopeFnsRevoked: provisioning and both planes work, and what the
// validator cannot see is refused by the database itself.
func checkScopeFnsRevoked(t *testing.T, m *Manager) {
	t.Helper()
	ctx := context.Background()
	key := agentKey("t-revoke", fmt.Sprintf("r-%d", time.Now().UnixNano()))
	t.Cleanup(func() { _, _ = m.DropScope(ctx, key) })
	evade(t, m, key)
	for _, call := range []string{`SELECT hold(1)`, `SELECT big()`} {
		if _, err := m.QueryCapped(ctx, key, call, nil); !pgCodeIn(err, "42501") {
			t.Errorf("%s: err = %v, want permission denied (42501)", call, err)
		}
	}
	// The move to the document plane takes the runtime's session lock.
	const chunks = `CREATE TABLE chunks (id TEXT PRIMARY KEY)`
	if _, err := m.Exec(ctx, key, chunks, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := m.DocPlane().Exec(ctx, key, chunks, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := m.AdoptAgentTables(ctx, key, []string{"chunks"}); err != nil {
		t.Errorf("AdoptAgentTables with the functions revoked: %v", err)
	}
	if removed, err := m.DropScope(ctx, key); err != nil || !removed {
		t.Errorf("DropScope = %v, %v", removed, err)
	}
}

// The documented admin is not a superuser, so it cannot revoke a built-in
// function: health says so until a superuser runs the documented SQL, and the
// admin keeps working after it.
func TestPostgres_DocumentedRevokeClosesTheFunctionsAndKeepsTheAdminWorking(t *testing.T) {
	dsn, name, admin := pgScratchDB(t)
	super := superuserOn(t, name)
	defer super.Close()
	ctx := context.Background()
	cfg := Config{PgDSN: dsn, StatementTimeoutMS: 30000, MaxRows: 100}

	before, err := NewPostgres(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarning(before, sharedFnsWarning) {
		t.Errorf("warnings before the revoke = %v, want the shared-functions one", before.Warnings())
	}
	_ = before.Close()

	guide, err := os.ReadFile("../../docs/SQL_MEMORY.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(guide), pgRevokeSharedFnsSQL) {
		t.Fatal("docs/SQL_MEMORY.md does not carry pgRevokeSharedFnsSQL word for word")
	}
	var adminRole string
	if err := admin.QueryRow(`SELECT current_user`).Scan(&adminRole); err != nil {
		t.Fatal(err)
	}
	// The statements the boot log gives, run as they are.
	open, remedy, err := revokeSharedFns(ctx, admin)
	if err != nil || !open || !strings.Contains(remedy, pgGrantAdminLocksSQL(q(adminRole)+", "+q(adminRole))) {
		t.Fatalf("revokeSharedFns as the documented admin = %v, %q, %v; want open with the statements to run", open, remedy, err)
	}
	if _, err := super.ExecContext(ctx, remedy); err != nil {
		t.Fatalf("%s: %v", remedy, err)
	}

	after, err := NewPostgres(ctx, cfg)
	if err != nil {
		t.Fatalf("boot after the revoke: %v", err)
	}
	defer after.Close()
	if hasWarning(after, sharedFnsWarning) {
		t.Error("the shared-functions warning is still reported after the revoke")
	}
	checkScopeFnsRevoked(t, after)
}

// A superuser admin closes them itself at boot, on a database already in use
// too, and the database's owner can still boot on it afterwards.
func TestPostgres_SuperuserAdminRevokesAtBoot(t *testing.T) {
	dsn, name, _ := pgScratchDB(t)
	sdsn := superuserDSN(t, name)
	ctx := context.Background()
	old, err := NewPostgres(ctx, Config{PgDSN: dsn, StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	_ = old.Close()

	m, err := NewPostgres(ctx, Config{PgDSN: sdsn, StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	if hasWarning(m, sharedFnsWarning) {
		t.Error("a superuser admin reports the shared-functions warning")
	}
	checkScopeFnsRevoked(t, m)
	_ = m.Close()

	owner, err := NewPostgres(ctx, Config{PgDSN: dsn, StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("boot as the database's owner after the revoke: %v", err)
	}
	_ = owner.Close()
}

// The main store takes advisory locks as a role of its own. If its tables are
// in this database after all, a revoke from PUBLIC would stop it.
func TestPostgres_SuperuserAdminLeavesAMainStoreDatabaseAlone(t *testing.T) {
	_, name, admin := pgScratchDB(t)
	sdsn := superuserDSN(t, name)
	for _, s := range []string{`CREATE SCHEMA app`, `CREATE TABLE app.schema_migrations (version bigint)`} {
		if _, err := admin.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	m, err := NewPostgres(context.Background(), Config{PgDSN: sdsn, StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if !hasWarning(m, sharedFnsWarning) {
		t.Error("no shared-functions warning, want one: the functions must stay open here")
	}
	var open bool
	if err := admin.QueryRow(`SELECT has_function_privilege('pg_advisory_lock(bigint)', 'EXECUTE')`).Scan(&open); err != nil || !open {
		t.Errorf("the database owner may call pg_advisory_lock = %v (%v), want true", open, err)
	}
}
