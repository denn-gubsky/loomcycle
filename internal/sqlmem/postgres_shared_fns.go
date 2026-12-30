package sqlmem

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
)

// postgres_shared_fns.go — what a scope role could use past its own schema:
// advisory locks (one table for the whole server, and the runtime's own
// provisioning locks are in it) and large objects (outside every schema, so
// outside the scope's quota and its drop). Three layers, each for what the one
// before cannot see:
//
//  1. the validator refuses the names (pgDeniedFn);
//  2. EXECUTE on them is revoked from PUBLIC, which is the only way a scope
//     role holds it. This is the hard bound: a function body may build a call
//     as text, past any check of names. Only a superuser may do it
//     (revokeSharedFns);
//  3. a connection an agent's statement ran on is reset before it goes back to
//     its pool, so a lock or a setting lasts one operation at most
//     (resetAgentConn).

// pgSharedFnsPredicate selects them from pg_proc p. The large-object functions
// are those that make or write one: lo_unlink stays, it only frees, and
// dropLargeObjects runs it as the scope role.
const pgSharedFnsPredicate = `p.pronamespace = 'pg_catalog'::regnamespace
       AND (p.proname ~ '^pg_(try_)?advisory_'
            OR p.proname IN ('lo_creat', 'lo_create', 'lo_from_bytea', 'lo_open',
                             'lo_put', 'lowrite', 'lo_truncate', 'lo_truncate64'))`

// pgRevokeSharedFnsSQL takes them from PUBLIC in the connected database. The
// guide carries it word for word, for an operator whose admin role is not a
// superuser (a test compares the two).
const pgRevokeSharedFnsSQL = `DO $$
DECLARE f regprocedure;
BEGIN
  FOR f IN
    SELECT p.oid FROM pg_catalog.pg_proc p
     WHERE ` + pgSharedFnsPredicate + `
  LOOP
    EXECUTE format('REVOKE EXECUTE ON FUNCTION %s FROM PUBLIC', f);
  END LOOP;
END $$;`

// pgGrantAdminLocksSQL keeps the runtime's own locks (pgMetaLockSQL,
// roleLockSQL, adoptTables) working for role, an SQL identifier, once PUBLIC
// has lost them.
func pgGrantAdminLocksSQL(role string) string {
	return `GRANT EXECUTE ON FUNCTION pg_advisory_lock(bigint), pg_advisory_unlock(bigint), pg_advisory_xact_lock(bigint) TO ` + role + `;`
}

// sharedFnsWarning is what health reports while PUBLIC still holds them.
const sharedFnsWarning = "sql memory: scope roles may still call the advisory-lock and large-object functions, so an agent's SQL can take locks shared by the whole database server or store data outside its quota. A superuser must revoke them once: see \"Shared functions\" in docs/SQL_MEMORY.md"

// revokeSharedFns takes the shared functions from PUBLIC when the admin role is
// a superuser, on a new database and one already in use alike (every boot
// checks), and reports whether PUBLIC still holds any. The documented admin is
// not a superuser and Postgres lets nobody else change a built-in function's
// grants, so there the operator runs the SQL and health says so until then.
//
// A database that also holds the main store (against the guide) is left alone:
// the store takes advisory locks as a role this one does not know.
func revokeSharedFns(ctx context.Context, admin *sql.DB) (open bool, err error) {
	const openSQL = `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_proc p,
	         aclexplode(COALESCE(p.proacl, acldefault('f', p.proowner))) a
	   WHERE a.grantee = 0 AND a.privilege_type = 'EXECUTE' AND ` + pgSharedFnsPredicate + `)`
	var super, mainStore bool
	var owner string
	if err := admin.QueryRowContext(ctx, openSQL).Scan(&open); err != nil || !open {
		return open, err
	}
	if err := admin.QueryRowContext(ctx,
		`SELECT (SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user),
		        to_regclass('public.schema_migrations') IS NOT NULL,
		        (SELECT pg_get_userbyid(datdba) FROM pg_catalog.pg_database WHERE datname = current_database())`).
		Scan(&super, &mainStore, &owner); err != nil {
		return true, err
	}
	if !super || mainStore {
		return true, nil
	}
	tx, err := admin.BeginTx(ctx, nil)
	if err != nil {
		return true, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, s := range []string{
		pgMetaLockSQL, // replicas booting at once would collide on the catalog rows
		// The owner too: the DSN may be moved to it, or this role lose superuser.
		pgGrantAdminLocksSQL("CURRENT_USER, " + q(owner)),
		pgRevokeSharedFnsSQL,
	} {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return true, err
		}
	}
	if err := tx.Commit(); err != nil {
		return true, err
	}
	slog.InfoContext(ctx, "sqlmem: revoked the advisory-lock and large-object functions from PUBLIC in the SQL Memory database")
	return false, nil
}

// pgResetTimeout bounds resetAgentConn's two round trips.
const pgResetTimeout = 5 * time.Second

// resetAgentConn returns a connection an agent's statement ran on to its pool
// with nothing of the statement's left in the session: advisory locks, settings,
// temporary tables, LISTENs, cursors. All of them outlive a rollback.
//
// DISCARD ALL is the cheapest reset that is complete: two short round trips,
// against a new connection and password exchange per operation for closing it.
// pg_advisory_unlock_all alone would leave the settings, and is itself revoked
// from the role. DeallocateAll goes first so the driver forgets the prepared
// statements the server is about to drop. A connection that cannot be reset
// (closed, or still in a transaction) is closed instead, which ends its session.
func resetAgentConn(conn *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), pgResetTimeout)
	defer cancel()
	_ = conn.Raw(func(dc any) error {
		c, ok := dc.(*stdlib.Conn)
		if !ok {
			return driver.ErrBadConn
		}
		pc := c.Conn()
		if err := pc.DeallocateAll(ctx); err != nil {
			return driver.ErrBadConn // database/sql then closes it
		}
		if _, err := pc.PgConn().Exec(ctx, `DISCARD ALL`).ReadAll(); err != nil {
			return driver.ErrBadConn
		}
		pc.PgConn().Frontend().SetMaxBodyLen(pgDefaultMaxBodyLen)
		return nil
	})
	_ = conn.Close()
}

// releaseScopeClosed is releaseScope for the rare whole-scope operations
// (export, restore, the move to the document plane), which use the pool
// directly: reading or writing an agent's tables runs the functions it attached
// to them, so the idle connections are closed rather than kept.
func (b *postgresBackend) releaseScopeClosed(sc *scopeConn) {
	sc.db.SetMaxIdleConns(0)
	sc.db.SetMaxIdleConns(pgScopeIdleConns)
	b.releaseScope(sc)
}

// pgUnlinkBatch bounds one statement of dropLargeObjects: each object unlinked
// holds a lock to the end of its transaction.
const pgUnlinkBatch = 1000

// dropLargeObjects removes the large objects a scope role owns. They sit in no
// schema, so DROP SCHEMA leaves them, and DROP ROLE is refused while the role
// owns one. Only the owner may unlink one (the admin is no superuser), so it
// runs on a connection of its own as the role.
func (b *postgresBackend) dropLargeObjects(ctx context.Context, role string) error {
	var any bool
	if err := b.admin.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_largeobject_metadata m
		                  JOIN pg_catalog.pg_roles r ON r.oid = m.lomowner WHERE r.rolname = $1)`, role).Scan(&any); err != nil {
		return err
	}
	if !any {
		return nil
	}
	db, connStr, err := b.openScopeDB(role)
	if err != nil {
		return err
	}
	defer func() {
		_ = db.Close()
		stdlib.UnregisterConnConfig(connStr)
	}()
	for {
		var n int
		if err := db.QueryRowContext(ctx, fmt.Sprintf(
			`SELECT count(pg_catalog.lo_unlink(o.oid)) FROM (
			   SELECT m.oid FROM pg_catalog.pg_largeobject_metadata m
			     JOIN pg_catalog.pg_roles r ON r.oid = m.lomowner
			    WHERE r.rolname = current_user LIMIT %d) o`, pgUnlinkBatch)).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
	}
}
