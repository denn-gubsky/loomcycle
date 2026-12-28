package sqlmem

import (
	"context"
	"database/sql"
	"testing"
)

// TestPostgres_BackupNeedsTheSuperuser pins the fact docs/BACKUP.md is built
// on: pg_dump as the runtime's own role cannot back up SQL Memory, because the
// scope roles own the tables, and a superuser can. The statement is the one
// pg_dump fails on: it locks every table before it reads any. If this test
// fails because the admin can now read scope tables, change the guide too.
func TestPostgres_BackupNeedsTheSuperuser(t *testing.T) {
	m, admin := pgTestManager(t, Config{})
	ctx := context.Background()
	key := agentKey("t1", "backup")
	if _, err := m.Exec(ctx, key, "CREATE TABLE notes (body TEXT)", nil, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	schema, _, err := pgScopeNames(key)
	if err != nil {
		t.Fatalf("pgScopeNames: %v", err)
	}
	lock := func(db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, "LOCK TABLE "+q(schema)+".notes IN ACCESS SHARE MODE")
		return err
	}

	var super bool
	var aux string
	if err := admin.QueryRowContext(ctx,
		`SELECT rolsuper, current_database() FROM pg_roles WHERE rolname = current_user`).Scan(&super, &aux); err != nil {
		t.Fatalf("read the admin role: %v", err)
	}
	if super {
		t.Skip("the aux admin is a superuser; run with a CREATEROLE admin, as CI does")
	}
	if err := lock(admin); !pgCodeIn(err, "42501") {
		t.Fatalf("the admin role locked a scope's table: err = %v, want permission denied (42501)", err)
	}

	t.Run("superuser can", func(t *testing.T) {
		db := superuserOn(t, aux)
		defer db.Close()
		if err := lock(db); err != nil {
			t.Fatalf("superuser: %v", err)
		}
	})
}
