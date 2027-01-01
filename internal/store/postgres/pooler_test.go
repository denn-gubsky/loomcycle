package postgres

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// poolerDSNEnv is the address of a PgBouncer in transaction mode before the
// test server (scripts/ci/with-pgbouncer.sh). Set, every fixture of this
// package runs its store through it.
const poolerDSNEnv = "LOOMCYCLE_TEST_PG_POOLER_DSN"

const pooledPassword = "pooled"

// createPooledRole makes the role a store uses behind the pooler, named as its
// schema. The role's own search_path names the schema, because a pooler
// refuses or drops a search_path in the address.
func createPooledRole(ctx context.Context, admin *pgxpool.Pool, schema string) error {
	_, err := admin.Exec(ctx, fmt.Sprintf(`CREATE ROLE %[1]s LOGIN SUPERUSER PASSWORD '%[2]s'; ALTER ROLE %[1]s SET search_path = %[1]s, public`, schema, pooledPassword))
	return err
}

// pooledDSN is the pooler's address as the schema's role.
func pooledDSN(t *testing.T, schema string) string {
	t.Helper()
	u, err := url.Parse(os.Getenv(poolerDSNEnv))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(schema, pooledPassword)
	return u.String()
}

// needsSettingsInTheDSN skips a test that gives its store a session setting in
// the address, which a pooler does not pass on.
func needsSettingsInTheDSN(t *testing.T) {
	t.Helper()
	if os.Getenv(poolerDSNEnv) != "" {
		t.Skip("a pooler does not pass on a session setting in the address")
	}
}

func withDatabase(t *testing.T, dsn, name string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// The two addresses are set apart from each other, so one may still name the
// database of yesterday: nothing is migrated then.
func TestOpen_RefusesADirectAddressOfAnotherDatabase(t *testing.T) {
	dsn := pgDSNFromEnv(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	other := uniqueSchemaName(t)
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+other); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, `DROP DATABASE `+other+` WITH (FORCE)`) }()
	otherDSN := withDatabase(t, dsn, other)

	s, err := Open(ctx, Config{DSN: dsn, DirectDSN: otherDSN, AutoMigrate: true})
	if err == nil {
		_ = s.Close()
		t.Fatal("opened with a direct address of another database")
	}
	if !strings.Contains(err.Error(), "pg_direct_dsn") {
		t.Errorf("refused with %v, want the setting named", err)
	}
	db, err := pgxpool.New(ctx, otherDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var migrated bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&migrated); err != nil || migrated {
		t.Errorf("the other database was migrated: %v (%v)", migrated, err)
	}
}

// Without a second address there is one pool.
func TestOpen_DirectPoolIsThePoolWithoutAPooler(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	if pooled := os.Getenv(poolerDSNEnv) != ""; (s.DirectPool() != s.Pool()) != pooled {
		t.Errorf("a pool of its own = %v, want %v", s.DirectPool() != s.Pool(), pooled)
	}
}

// Behind the pooler a session's lock works on the direct pool only.
func TestDirectPool_CarriesAdvisoryLocksPastThePooler(t *testing.T) {
	if os.Getenv(poolerDSNEnv) == "" {
		t.Skip(poolerDSNEnv + " is not set")
	}
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	ctx := context.Background()
	backends := func(pool *pgxpool.Pool) int {
		// Another client's open transactions make the pooler hand out another
		// server connection for each statement of this one.
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		seen := map[int]bool{}
		for range 6 {
			var pid int
			if err := conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			seen[pid] = true
			tx, err := s.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `SELECT 1`); err != nil {
				t.Fatal(errors.Join(err, tx.Rollback(ctx)))
			}
			if len(seen) == 1 && pool == s.pool {
				defer func() { _ = tx.Rollback(ctx) }()
				continue
			}
			_ = tx.Rollback(ctx)
		}
		return len(seen)
	}
	if n := backends(s.DirectPool()); n != 1 {
		t.Errorf("one direct connection used %d server connections, want 1", n)
	}
	if n := backends(s.pool); n < 2 {
		t.Errorf("one pooled connection used %d server connection: the pooler is not in transaction mode", n)
	}
}
