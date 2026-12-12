package sqlmem

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"testing"
)

// The tests' view of scope names (RFC HY). Names depend on the SQL Memory
// database's installation, so pgScopeNames derives them with the aux test
// database's installation when one is configured, and with the legacy names
// otherwise (the pure derivation tests need no database).

var (
	auxNamerOnce sync.Once
	auxNamer     pgNamer
	auxNamerErr  error
)

func testNamer() (pgNamer, error) {
	auxNamerOnce.Do(func() {
		dsn := os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN")
		if dsn == "" {
			auxNamer = pgNamer{version: 1}
			return
		}
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			auxNamerErr = err
			return
		}
		defer func() { _ = db.Close() }()
		ctx := context.Background()
		if err := ensureMetaTable(ctx, db); err != nil {
			auxNamerErr = err
			return
		}
		in, err := readInstallation(ctx, db)
		if err != nil {
			auxNamerErr = err
			return
		}
		auxNamer = pgNamer{installation: in.id, version: in.namesVersion}
	})
	return auxNamer, auxNamerErr
}

// pgScopeNames derives key's names as the aux test database's servers do.
func pgScopeNames(key ScopeKey) (schema, role string, err error) {
	n, err := testNamer()
	if err != nil {
		return "", "", err
	}
	return n.names(key)
}

func agentRoleOf(t *testing.T, agentSchema string) string {
	t.Helper()
	r, ok := pgAgentRole(agentSchema)
	if !ok {
		t.Fatalf("no agent role for %q", agentSchema)
	}
	return r
}

func docRoleOf(t *testing.T, agentSchema string) string {
	t.Helper()
	_, r, ok := pgDocPair(agentSchema)
	if !ok {
		t.Fatalf("no doc role for %q", agentSchema)
	}
	return r
}

// sameInstallation makes the SQL Memory database behind db derive the aux
// test database's names: the case of a database copied from another
// deployment, which the ownership check still guards (RFC HY §7). Call it
// before the second deployment's NewPostgres.
func sameInstallation(t *testing.T, db *sql.DB) {
	t.Helper()
	n, err := testNamer()
	if err != nil {
		t.Fatalf("aux installation: %v", err)
	}
	ctx := context.Background()
	if err := ensureMetaTable(ctx, db); err != nil {
		t.Fatalf("meta tables: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE sqlmem_meta.installation SET id = $1, names_version = $2`, n.installation, n.version); err != nil {
		t.Fatalf("copy installation: %v", err)
	}
}
