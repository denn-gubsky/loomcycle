package sqlmem

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
)

// Scope role names are derived from the scope key alone, and Postgres roles
// are cluster-wide, so two deployments on one cluster derive the same role for
// the same scope. These tests stand up a second deployment (its own database on
// the same cluster) and check that it refuses a role the first one created,
// changing nothing of it.

// pgSecondAdmin creates a login role with CREATEROLE and CREATE on the scratch
// database, standing in for the admin role of a second deployment. Its DSN is
// the scratch DSN with this user. The role is dropped after the scratch
// database (call it before pgScratchDB, cleanups run in reverse).
func pgSecondAdmin(t *testing.T) (user, password string) {
	t.Helper()
	auxDSN := os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN")
	if auxDSN == "" {
		t.Skip("set LOOMCYCLE_TEST_SQLMEM_PG_DSN to run the postgres SQL Memory tests")
	}
	aux, err := sql.Open("pgx", auxDSN)
	if err != nil {
		t.Fatalf("open aux: %v", err)
	}
	defer func() { _ = aux.Close() }()
	user = fmt.Sprintf("sqlmem_test_admin_%d_%d", os.Getpid(), time.Now().UnixNano())
	password = "second-deployment-admin-pw"
	if _, err := aux.ExecContext(context.Background(),
		`CREATE ROLE `+q(user)+` LOGIN CREATEROLE PASSWORD `+lit(password)); err != nil {
		t.Skipf("the aux admin may not create a second admin role: %v", err)
	}
	t.Cleanup(func() {
		aux, err := sql.Open("pgx", auxDSN)
		if err != nil {
			return
		}
		defer func() { _ = aux.Close() }()
		if _, err := aux.ExecContext(context.Background(), `DROP ROLE IF EXISTS `+q(user)); err != nil {
			t.Errorf("drop second admin role: %v", err)
		}
	})
	return user, password
}

func withUser(t *testing.T, dsn, user, password string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.User = url.UserPassword(user, password)
	return u.String()
}

// roleConfig is the role's baked settings (search_path, statement_timeout ...).
func roleConfig(t *testing.T, raw *sql.DB, role string) string {
	t.Helper()
	var cfg sql.NullString
	if err := raw.QueryRowContext(context.Background(),
		`SELECT array_to_string(rolconfig, ',') FROM pg_roles WHERE rolname = $1`, role).Scan(&cfg); err != nil {
		t.Fatalf("read role config of %s: %v", role, err)
	}
	return cfg.String
}

// grantsTo counts the schema privileges the database behind db gives role.
func grantsTo(t *testing.T, db *sql.DB, role string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM pg_namespace n, aclexplode(n.nspacl) a
		  WHERE a.grantee = (SELECT oid FROM pg_roles WHERE rolname = $1)`, role).Scan(&n); err != nil {
		t.Fatalf("count grants to %s: %v", role, err)
	}
	return n
}

// readAsScopeRole opens a FRESH connection as the scope role with the first
// deployment's derived password (so a changed password shows) and reads the
// row the first deployment wrote.
func readAsScopeRole(t *testing.T, b *postgresBackend, schema, role string) error {
	t.Helper()
	db, connStr, err := b.openScopeDB(role)
	if err != nil {
		return err
	}
	defer stdlib.UnregisterConnConfig(connStr)
	defer func() { _ = db.Close() }()
	var body string
	if err := db.QueryRowContext(context.Background(),
		`SELECT body FROM `+q(schema)+`.notes`).Scan(&body); err != nil {
		return err
	}
	if body != "kept" {
		return fmt.Errorf("body = %q, want kept", body)
	}
	return nil
}

// firstDeployment provisions key in the aux database and writes one row.
func firstDeployment(t *testing.T, key ScopeKey) (*Manager, *sql.DB, *postgresBackend) {
	t.Helper()
	m, raw := pgTestManager(t, Config{})
	ctx := context.Background()
	if _, err := m.Exec(ctx, key, "CREATE TABLE notes (body TEXT)", nil, 0); err != nil {
		t.Fatalf("first deployment create: %v", err)
	}
	if _, err := m.Exec(ctx, key, "INSERT INTO notes VALUES ('kept')", nil, 0); err != nil {
		t.Fatalf("first deployment insert: %v", err)
	}
	return m, raw, m.backend.(*postgresBackend)
}

// assertSecondRefused checks the second deployment's error and that the first
// deployment's role kept its password, settings and grants.
func assertSecondRefused(t *testing.T, err error, raw, second *sql.DB, bA *postgresBackend, schema, role, cfgBefore string) {
	t.Helper()
	if !errors.Is(err, ErrScopeRoleNotOwned) {
		t.Errorf("second deployment's op: err = %v; want ErrScopeRoleNotOwned", err)
	}
	if got := roleConfig(t, raw, role); got != cfgBefore {
		t.Errorf("role settings changed by the second deployment:\n before %s\n after  %s", cfgBefore, got)
	}
	if n := grantsTo(t, second, role); n != 0 {
		t.Errorf("the second deployment granted the first's role %d schema privileges in its own database", n)
	}
	if err := readAsScopeRole(t, bA, schema, role); err != nil {
		t.Errorf("the first deployment can no longer use its role: %v", err)
	}
}

// TestPostgres_SecondDeploymentWithAnotherAdminIsRefusedTheRole: the second
// deployment's admin is a different role that may alter the first's scope role
// (as a superuser, or any CREATEROLE role on Postgres 15 and older, may). It
// must refuse the role and leave its password, settings and grants alone, and
// its scope drop must not end the first deployment's sessions.
func TestPostgres_SecondDeploymentWithAnotherAdminIsRefusedTheRole(t *testing.T) {
	key := agentKey("default", "shared-name")
	_, raw, bA := firstDeployment(t, key)
	schema, role, err := pgScopeNames(key)
	if err != nil {
		t.Fatal(err)
	}
	user, pw := pgSecondAdmin(t)
	ctx := context.Background()
	// Postgres 16+ lets only a role holding ADMIN OPTION alter another role;
	// grant it, so this case is the one where Postgres itself would not stop
	// the takeover.
	if _, err := raw.ExecContext(ctx, `GRANT `+q(role)+` TO `+q(user)+` WITH ADMIN OPTION`); err != nil {
		t.Fatalf("grant admin option: %v", err)
	}
	dsn, name, second := pgScratchDB(t)
	if _, err := second.ExecContext(ctx, `GRANT CREATE ON DATABASE `+q(name)+` TO `+q(user)); err != nil {
		t.Fatalf("grant create on scratch database: %v", err)
	}
	// The second deployment's own admin makes its meta tables.
	asSecond, err := sql.Open("pgx", withUser(t, dsn, user, pw))
	if err != nil {
		t.Fatal(err)
	}
	sameInstallation(t, asSecond)
	_ = asSecond.Close()
	cfgBefore := roleConfig(t, raw, role)

	mB, err := NewPostgres(ctx, Config{PgDSN: withUser(t, dsn, user, pw), StatementTimeoutMS: 12345, MaxRows: 100})
	if err != nil {
		t.Fatalf("second deployment NewPostgres: %v", err)
	}
	t.Cleanup(func() { _ = mB.Close() })

	_, err = mB.Exec(ctx, key, "CREATE TABLE theirs (x INT)", nil, 0)
	assertSecondRefused(t, err, raw, second, bA, schema, role, cfgBefore)

	// The second deployment's drop of the same scope must leave the first's role
	// and its live session alone.
	tx, release, err := bA.beginTx(ctx, key)
	if err != nil {
		t.Fatalf("first deployment begin: %v", err)
	}
	defer release()
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "INSERT INTO notes VALUES ('during')"); err != nil {
		t.Fatalf("first deployment insert in txn: %v", err)
	}
	if _, err := mB.backend.(*postgresBackend).dropScope(key); err != nil {
		t.Fatalf("second deployment dropScope: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Errorf("the second deployment's scope drop ended the first deployment's session: %v", err)
	}
	var exists bool
	if err := raw.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, role).Scan(&exists); err != nil || !exists {
		t.Errorf("the first deployment's role is gone after the second's drop (exists=%v, err=%v)", exists, err)
	}
}

// TestPostgres_SecondDeploymentSharingTheAdminIsRefusedTheRole: both
// deployments use one admin role, which Postgres lets alter every role it
// created. The second deployment's database holds a leftover schema of the
// scope (an earlier, failed provisioning) without a grant: that is no claim.
func TestPostgres_SecondDeploymentSharingTheAdminIsRefusedTheRole(t *testing.T) {
	key := agentKey("default", "shared-admin")
	_, raw, bA := firstDeployment(t, key)
	schema, role, err := pgScopeNames(key)
	if err != nil {
		t.Fatal(err)
	}
	dsn, _, second := pgScratchDB(t)
	sameInstallation(t, second)
	ctx := context.Background()
	if _, err := second.ExecContext(ctx, `CREATE SCHEMA `+q(schema)); err != nil {
		t.Fatalf("leftover schema: %v", err)
	}
	cfgBefore := roleConfig(t, raw, role)

	mB, err := NewPostgres(ctx, Config{PgDSN: dsn, StatementTimeoutMS: 12345, MaxRows: 100})
	if err != nil {
		t.Fatalf("second deployment NewPostgres: %v", err)
	}
	t.Cleanup(func() { _ = mB.Close() })

	_, err = mB.Query(ctx, key, "SELECT 1", nil)
	assertSecondRefused(t, err, raw, second, bA, schema, role, cfgBefore)

	// The document plane has its own role, derived the same way.
	_, err = mB.DocPlane().Exec(ctx, key, "CREATE TABLE docs (x INT)", nil, 0)
	if !errors.Is(err, ErrScopeRoleNotOwned) {
		t.Fatalf("second deployment's document-plane op: err = %v; want ErrScopeRoleNotOwned", err)
	}
	if !strings.Contains(err.Error(), "another deployment") {
		t.Errorf("the refusal does not say what is wrong: %v", err)
	}
}

// TestPostgres_RoleProvisionedBeforeOwnershipRecordsIsStillOwned: an install
// whose roles were created before this version recorded them keeps them. The
// role's grant on its schema in this database is the proof.
func TestPostgres_RoleProvisionedBeforeOwnershipRecordsIsStillOwned(t *testing.T) {
	key := agentKey("t-legacy", "agent")
	m, raw, _ := firstDeployment(t, key)
	ctx := context.Background()
	if _, err := m.DocPlane().Exec(ctx, key, "CREATE TABLE docs (body TEXT)", nil, 0); err != nil {
		t.Fatalf("document plane create: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// What an install from before the record looks like.
	if _, err := raw.ExecContext(ctx, `TRUNCATE sqlmem_meta.scope_roles`); err != nil {
		t.Fatalf("clear ownership records: %v", err)
	}

	m2, err := NewPostgres(ctx, Config{PgDSN: os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN"), StatementTimeoutMS: 30000, MaxRows: 100})
	if err != nil {
		t.Fatalf("NewPostgres after upgrade: %v", err)
	}
	t.Cleanup(func() { _ = m2.Close() })
	res, err := m2.Query(ctx, key, "SELECT body FROM notes", nil)
	if err != nil {
		t.Fatalf("read after upgrade: %v", err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != "kept" {
		t.Fatalf("rows after upgrade = %v, want [[kept]]", res.Rows)
	}
	if _, err := m2.DocPlane().Exec(ctx, key, "INSERT INTO docs VALUES ('x')", nil, 0); err != nil {
		t.Fatalf("document plane write after upgrade: %v", err)
	}
	var n int
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM sqlmem_meta.scope_roles`).Scan(&n); err != nil {
		t.Fatalf("count ownership records: %v", err)
	}
	if n != 2 {
		t.Errorf("ownership records after upgrade = %d, want 2 (both planes' roles)", n)
	}
}

// TestPostgres_ReplicasOfOneDeploymentAllClaimANewScope: replicas share the
// database, so one creates the role and the others find it recorded; none is
// refused by the ownership check.
func TestPostgres_ReplicasOfOneDeploymentAllClaimANewScope(t *testing.T) {
	_, raw := pgTestManager(t, Config{})
	ctx := context.Background()
	const replicas = 4
	ms := make([]*Manager, replicas)
	for i := range ms {
		m, err := NewPostgres(ctx, Config{PgDSN: os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN"), StatementTimeoutMS: 30000, MaxRows: 100})
		if err != nil {
			t.Fatalf("replica %d: %v", i, err)
		}
		t.Cleanup(func() { _ = m.Close() })
		ms[i] = m
	}
	key := agentKey("t-replicas", "fresh")
	var wg sync.WaitGroup
	errs := make(chan error, replicas)
	for _, m := range ms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Query(ctx, key, "SELECT 1", nil); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("a replica's first touch failed: %v", err)
	}
	_, role, err := pgScopeNames(key)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM sqlmem_meta.scope_roles WHERE role_name = $1`, role).Scan(&n); err != nil {
		t.Fatalf("count records: %v", err)
	}
	if n != 1 {
		t.Errorf("ownership records for the role = %d, want 1", n)
	}
}
