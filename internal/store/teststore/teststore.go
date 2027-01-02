// Package teststore opens stores for tests.
//
// Opening a store the ordinary way replays every migration, which costs more
// than most tests do. This package migrates one store per test process and gives
// each test a copy of it.
//
// Use Open wherever a test needs "a store". Use SQLite only where the test reads
// or writes the database file itself. A test of migrations, upgrades or Open
// calls the backend's own Open. Tests inside a backend's package cannot import
// this one and do the same.
package teststore

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"reflect"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlite"
)

// Store is what every backend offers, beyond store.Store the two calls a
// production binary makes on the concrete type.
type Store interface {
	store.Store
	PoolStats() store.PoolStats
	SchemaTables(context.Context) ([]string, error)
}

// Open opens a migrated, empty store. path is ":memory:" for a store of its own,
// or a file, which a later Open of the same path reopens with its rows. The
// store is closed when t ends; closing it earlier is fine. It is a SQLite store,
// or a Postgres one when PostgresEnv is set.
func Open(t testing.TB, path string) (Store, error) {
	t.Helper()
	if os.Getenv(PostgresEnv) != "" {
		return openPostgres(t, path)
	}
	s, err := SQLite(t, path)
	if err != nil {
		return nil, err // not s: a nil *sqlite.Store is a non-nil Store
	}
	return s, nil
}

// SQLite is Open for a test that is about SQLite, or that opens the file at path
// with its own connection.
func SQLite(t testing.TB, path string) (*sqlite.Store, error) {
	t.Helper()
	s, err := openSQLite(path)
	if err != nil {
		return nil, err
	}
	if _, one := oneConnection.Load(t); one {
		limitToOneConnection(s)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, nil
}

var oneConnection sync.Map // testing.TB -> struct{}

// OneConnection makes every store t opens from here on use one connection, so
// its callers queue in database/sql for it. A test in a testing/synctest bubble
// needs that: with more, a writer that finds the database busy sleeps inside
// SQLite, on the fake clock, and a goroutine waiting for a mutex that writer
// holds stops the clock for good.
func OneConnection(t testing.TB) {
	oneConnection.Store(t, struct{}{})
	t.Cleanup(func() { oneConnection.Delete(t) })
}

// limitToOneConnection reaches into s for its pool, which has no setting: a
// real deployment has no use for one.
func limitToOneConnection(s *sqlite.Store) {
	db := reflect.ValueOf(s).Elem().FieldByName("db")
	(*(**sql.DB)(db.Addr().UnsafePointer())).SetMaxOpenConns(1)
}

// sqliteTemplate stays open for the life of the process: the in-memory database
// goes away with its last connection.
var sqliteTemplate = sync.OnceValues(func() (*sqlite.Store, error) { return sqlite.Open(":memory:") })

func openSQLite(path string) (*sqlite.Store, error) {
	if path != ":memory:" {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			return sqlite.Open(path) // a reopen keeps the rows; any other error is Open's to report
		}
	}
	tmpl, err := sqliteTemplate()
	if err != nil {
		return nil, err
	}
	return tmpl.Clone(context.Background(), path)
}
