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
	"errors"
	"io/fs"
	"os"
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
// or a Postgres one when PostgresEnv is set and t is not OnFakeClock.
func Open(t testing.TB, path string) (Store, error) {
	t.Helper()
	if _, fake := onFakeClock.Load(t); os.Getenv(PostgresEnv) != "" && !fake {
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
	if _, fake := onFakeClock.Load(t); fake {
		s.SetMaxOpenConns(1)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, nil
}

var onFakeClock sync.Map // testing.TB -> struct{}

// OnFakeClock makes every store t opens from here on fit a testing/synctest
// bubble: a SQLite one, also when PostgresEnv is set, because a goroutine that
// reads a real connection stops the fake clock; and with a single connection, so
// that its callers queue in database/sql. With more, a writer that finds the
// database busy sleeps inside SQLite, on the fake clock, and a goroutine waiting
// for a mutex that writer holds stops the clock for good.
func OnFakeClock(t testing.TB) {
	onFakeClock.Store(t, struct{}{})
	t.Cleanup(func() { onFakeClock.Delete(t) })
}

// sqliteTemplate stays open for the life of the process: the in-memory database
// goes away with its last connection. It opens as the process starts, not at the
// first Open: a pool opened inside a synctest bubble leaves its goroutine there,
// and the bubble then never ends.
var sqliteTemplate, errSQLiteTemplate = sqlite.Open(":memory:")

func openSQLite(path string) (*sqlite.Store, error) {
	if path != ":memory:" {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			return sqlite.Open(path) // a reopen keeps the rows; any other error is Open's to report
		}
	}
	if errSQLiteTemplate != nil {
		return nil, errSQLiteTemplate
	}
	return sqliteTemplate.Clone(context.Background(), path)
}
