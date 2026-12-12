package sqlmem

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
)

// A role two deployments both recorded (taken over before the ownership
// record existed, RFC HY ruling 6) is still in use in the other database. Its
// record in this database proves nothing then: each side must see the other's
// use (objects that depend on the role there, or a session there) and refuse.

// TestPostgres_RoleUsedInAnotherDatabaseIsRefusedOnBothSides: both
// deployments recorded the role and granted it their schema. Neither may
// provision it any more, and neither's drop may remove it.
func TestPostgres_RoleUsedInAnotherDatabaseIsRefusedOnBothSides(t *testing.T) {
	key := agentKey("default", "taken-over")
	_, raw, _ := firstDeployment(t, key)
	schema, role, err := pgScopeNames(key)
	if err != nil {
		t.Fatal(err)
	}
	dsn, _, second := pgScratchDB(t)
	ctx := context.Background()

	mB, err := NewPostgres(ctx, Config{PgDSN: dsn, StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("second deployment NewPostgres: %v", err)
	}
	t.Cleanup(func() { _ = mB.Close() })
	// What a takeover from before the record left in the second database: the
	// role recorded as its own, its schema granted to the role.
	for _, s := range []string{
		`CREATE SCHEMA ` + q(schema),
		`GRANT USAGE, CREATE ON SCHEMA ` + q(schema) + ` TO ` + q(role),
		`INSERT INTO sqlmem_meta.scope_roles (role_name, role_oid) SELECT rolname, oid FROM pg_roles WHERE rolname = ` + lit(role),
	} {
		if _, err := second.ExecContext(ctx, s); err != nil {
			t.Fatalf("set up the taken-over role: %v", err)
		}
	}
	cfgBefore := roleConfig(t, raw, role)

	// The first deployment, booted again (its first touch provisions).
	mA2, err := NewPostgres(ctx, Config{PgDSN: os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN"), StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("first deployment reboot: %v", err)
	}
	t.Cleanup(func() { _ = mA2.Close() })
	if _, err := mA2.Query(ctx, key, "SELECT 1", nil); !errors.Is(err, ErrScopeRoleNotOwned) {
		t.Errorf("first deployment's op on the shared role: err = %v; want ErrScopeRoleNotOwned", err)
	}
	if _, err := mB.Exec(ctx, key, "CREATE TABLE theirs (x INT)", nil, 0); !errors.Is(err, ErrScopeRoleNotOwned) {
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

// TestPostgres_RoleWithASessionOnAnotherDatabaseIsRefused: the role depends on
// nothing in another database, but a session of it is open there. That is
// another deployment using it, and provisioning refuses; once the session is
// gone, this deployment's own role is served again (no lasting false refusal).
func TestPostgres_RoleWithASessionOnAnotherDatabaseIsRefused(t *testing.T) {
	key := agentKey("default", "session-elsewhere")
	_, _, bA := firstDeployment(t, key)
	_, role, err := pgScopeNames(key)
	if err != nil {
		t.Fatal(err)
	}
	_, name, _ := pgScratchDB(t)
	ctx := context.Background()

	// A session of the scope role on the other database (PUBLIC may connect).
	scfg := bA.baseCfg.Copy()
	scfg.Database = name
	scfg.User = role
	scfg.Password = bA.derivePassword(role)
	connStr := stdlib.RegisterConnConfig(scfg)
	defer stdlib.UnregisterConnConfig(connStr)
	other, err := sql.Open("pgx", connStr)
	if err != nil {
		t.Fatalf("open other-database session: %v", err)
	}
	conn, err := other.Conn(ctx)
	if err != nil {
		_ = other.Close()
		t.Fatalf("connect as the scope role to the other database: %v", err)
	}

	mA2, err := NewPostgres(ctx, Config{PgDSN: os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN"), StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("first deployment reboot: %v", err)
	}
	t.Cleanup(func() { _ = mA2.Close() })
	if _, err := mA2.Query(ctx, key, "SELECT 1", nil); !errors.Is(err, ErrScopeRoleNotOwned) {
		t.Errorf("op while the role has a session on another database: err = %v; want ErrScopeRoleNotOwned", err)
	}

	_ = conn.Close()
	_ = other.Close()
	// A backend leaves pg_stat_activity shortly after its client goes.
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := mA2.Query(ctx, key, "SELECT 1", nil)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrScopeRoleNotOwned) || time.Now().After(deadline) {
			t.Fatalf("op after the other session closed: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
