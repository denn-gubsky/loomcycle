package sqlmem

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// A role two deployments both recorded (taken over before the ownership
// record existed, RFC HY ruling 6) owns objects in the other deployment's
// database: the tables its agent and Document tool created there. Its record
// in this database proves nothing then, and each side refuses it. Only owner
// dependencies count: a grant to the role, or a session of it, can come from
// someone with no claim on the role, and must not veto this deployment's own.

// openAs opens a pool on database dbName of the cluster behind base, as user.
func openAs(t *testing.T, base *pgx.ConnConfig, dbName, user, password string) *sql.DB {
	t.Helper()
	cfg := base.Copy()
	cfg.Database = dbName
	cfg.User = user
	cfg.Password = password
	connStr := stdlib.RegisterConnConfig(cfg)
	db, err := sql.Open("pgx", connStr)
	if err != nil {
		stdlib.UnregisterConnConfig(connStr)
		t.Fatalf("open %s on %s: %v", user, dbName, err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		stdlib.UnregisterConnConfig(connStr)
	})
	return db
}

// rebootFirst boots the first deployment again, so its next touch of a scope
// provisions (and so runs the ownership check).
func rebootFirst(t *testing.T) *Manager {
	t.Helper()
	m, err := NewPostgres(context.Background(), Config{PgDSN: os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN"), StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("first deployment reboot: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// TestPostgres_RoleOwningObjectsInAnotherDatabaseIsRefusedOnBothSides: both
// deployments recorded the role, and it owns a table in each database. Neither
// may provision it any more, and neither's drop may remove it.
func TestPostgres_RoleOwningObjectsInAnotherDatabaseIsRefusedOnBothSides(t *testing.T) {
	key := agentKey("default", "taken-over")
	_, raw, bA := firstDeployment(t, key)
	schema, role, err := pgScopeNames(key)
	if err != nil {
		t.Fatal(err)
	}
	dsn, name, second := pgScratchDB(t)
	sameInstallation(t, second)
	ctx := context.Background()

	mB, err := NewPostgres(ctx, Config{PgDSN: dsn, StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("second deployment NewPostgres: %v", err)
	}
	t.Cleanup(func() { _ = mB.Close() })
	// What a takeover from before the record left in the second database: the
	// role recorded as its own, its schema granted to it, a table it created.
	for _, s := range []string{
		`CREATE SCHEMA ` + q(schema),
		`GRANT USAGE, CREATE ON SCHEMA ` + q(schema) + ` TO ` + q(role),
		`INSERT INTO sqlmem_meta.scope_roles (role_name, role_oid) SELECT rolname, oid FROM pg_roles WHERE rolname = ` + lit(role),
	} {
		if _, err := second.ExecContext(ctx, s); err != nil {
			t.Fatalf("set up the taken-over role: %v", err)
		}
	}
	asRole := openAs(t, bA.baseCfg, name, role, bA.derivePassword(role))
	if _, err := asRole.ExecContext(ctx, `CREATE TABLE `+q(schema)+`.theirs (x INT)`); err != nil {
		t.Fatalf("the role's table in the second database: %v", err)
	}
	_ = asRole.Close()
	cfgBefore := roleConfig(t, raw, role)

	mA2 := rebootFirst(t)
	if _, err := mA2.Query(ctx, key, "SELECT 1", nil); !errors.Is(err, ErrScopeRoleNotOwned) {
		t.Errorf("first deployment's op on the shared role: err = %v; want ErrScopeRoleNotOwned", err)
	}
	if _, err := mB.Exec(ctx, key, "CREATE TABLE more (x INT)", nil, 0); !errors.Is(err, ErrScopeRoleNotOwned) {
		t.Errorf("second deployment's op on the shared role: err = %v; want ErrScopeRoleNotOwned", err)
	}
	if got := roleConfig(t, raw, role); got != cfgBefore {
		t.Errorf("role settings changed:\n before %s\n after  %s", cfgBefore, got)
	}

	if _, err := mB.backend.(*postgresBackend).dropScope(key); err != nil {
		t.Fatalf("second deployment dropScope: %v", err)
	}
	var exists bool
	if err := raw.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, role).Scan(&exists); err != nil || !exists {
		t.Errorf("the shared role is gone after the second deployment's drop (exists=%v, err=%v)", exists, err)
	}
}

// TestPostgres_GrantToTheRoleInAnotherDatabaseDoesNotVetoIt: an unrelated
// user of another database on the cluster grants our scope role a privilege on
// its own table. That writes a dependency on the role there, but proves
// nothing: anyone may grant to any role. Our deployment keeps its role.
func TestPostgres_GrantToTheRoleInAnotherDatabaseDoesNotVetoIt(t *testing.T) {
	key := agentKey("default", "granted-elsewhere")
	_, _, bA := firstDeployment(t, key)
	_, role, err := pgScopeNames(key)
	if err != nil {
		t.Fatal(err)
	}
	user, pw := pgSecondAdmin(t)
	_, name, second := pgScratchDB(t)
	ctx := context.Background()
	if _, err := second.ExecContext(ctx, `GRANT CREATE ON SCHEMA public TO `+q(user)); err != nil {
		t.Fatalf("let the outsider create in the other database: %v", err)
	}
	outsider := openAs(t, bA.baseCfg, name, user, pw)
	for _, s := range []string{
		`CREATE TABLE public.outsider_t (x INT)`,
		`GRANT SELECT ON public.outsider_t TO ` + q(role),
	} {
		if _, err := outsider.ExecContext(ctx, s); err != nil {
			t.Fatalf("outsider: %v", err)
		}
	}

	mA2 := rebootFirst(t)
	if _, err := mA2.Query(ctx, key, "SELECT 1", nil); err != nil {
		t.Errorf("an outsider's grant to the role vetoed this deployment's own scope: %v", err)
	}
}

// TestPostgres_SessionOnAnotherDatabaseDoesNotVetoTheRole: a session of the
// scope role on another database is a weak, transient signal (logged, not
// refused); the ownership record decides.
func TestPostgres_SessionOnAnotherDatabaseDoesNotVetoTheRole(t *testing.T) {
	key := agentKey("default", "session-elsewhere")
	_, _, bA := firstDeployment(t, key)
	_, role, err := pgScopeNames(key)
	if err != nil {
		t.Fatal(err)
	}
	_, name, _ := pgScratchDB(t)
	ctx := context.Background()

	other := openAs(t, bA.baseCfg, name, role, bA.derivePassword(role))
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatalf("connect as the scope role to the other database: %v", err)
	}
	defer func() { _ = conn.Close() }()

	mA2 := rebootFirst(t)
	if _, err := mA2.Query(ctx, key, "SELECT 1", nil); err != nil {
		t.Errorf("a session on another database vetoed this deployment's own scope: %v", err)
	}
}

// lockedBuffer is a bytes.Buffer safe for the logger's concurrent writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// captureLog routes the default logger into a buffer for the test's length.
// The package's tests do not run in parallel, so swapping the default is safe.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// TestPostgres_SchemaGrantInAnotherDatabaseWarnsAndServes: another database
// grants our scope role a schema named exactly like the scope's own, which is
// what another deployment's provisioning would leave, and also what anyone who
// reads the role's name in pg_roles can plant. It is logged as a warning and
// the scope is served.
func TestPostgres_SchemaGrantInAnotherDatabaseWarnsAndServes(t *testing.T) {
	key := agentKey("default", "schema-granted-elsewhere")
	_, _, bA := firstDeployment(t, key)
	schema, role, err := pgScopeNames(key)
	if err != nil {
		t.Fatal(err)
	}
	user, pw := pgSecondAdmin(t)
	_, name, second := pgScratchDB(t)
	ctx := context.Background()
	if _, err := second.ExecContext(ctx, `GRANT CREATE ON DATABASE `+q(name)+` TO `+q(user)); err != nil {
		t.Fatalf("let the outsider create schemas: %v", err)
	}
	outsider := openAs(t, bA.baseCfg, name, user, pw)
	for _, s := range []string{
		`CREATE SCHEMA ` + q(schema),
		`GRANT USAGE, CREATE ON SCHEMA ` + q(schema) + ` TO ` + q(role),
	} {
		if _, err := outsider.ExecContext(ctx, s); err != nil {
			t.Fatalf("outsider: %v", err)
		}
	}

	logs := captureLog(t)
	mA2 := rebootFirst(t)
	if _, err := mA2.Query(ctx, key, "SELECT 1", nil); err != nil {
		t.Fatalf("a schema grant in another database vetoed this deployment's own scope: %v", err)
	}
	got := logs.String()
	if !strings.Contains(got, "granted a schema in another database") || !strings.Contains(got, role) {
		t.Errorf("no warning for the schema grant in another database; log:\n%s", got)
	}
}
