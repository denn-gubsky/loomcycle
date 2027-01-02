//go:build !sqlite_vec

package teststore

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/postgres"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlite"
)

// Both backends satisfy Store, so a test written against it can run on either.
var (
	_ Store = (*sqlite.Store)(nil)
	_ Store = (*postgres.Store)(nil)
)

// dump lists every schema object of the database file and how many rows each
// table holds.
func dump(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT type, name, COALESCE(sql, '') FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out, tables []string
	for rows.Next() {
		var typ, name, ddl string
		if err := rows.Scan(&typ, &name, &ddl); err != nil {
			t.Fatal(err)
		}
		out = append(out, typ+" "+name+" "+ddl)
		if typ == "table" {
			tables = append(tables, name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, name := range tables {
		var n string
		if err := db.QueryRow(`SELECT '` + name + ` rows: ' || COUNT(*) FROM "` + name + `"`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func TestSQLite_GivesWhatMigratingFromScratchGives(t *testing.T) {
	dir := t.TempDir()
	migrated, err := sqlite.Open(filepath.Join(dir, "real.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := migrated.Close(); err != nil {
		t.Fatal(err)
	}
	copied, err := SQLite(t, filepath.Join(dir, "copy.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := copied.Close(); err != nil {
		t.Fatal(err)
	}
	want, got := dump(t, filepath.Join(dir, "real.db")), dump(t, filepath.Join(dir, "copy.db"))
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("a store from the template differs from a migrated one:\n got %d objects\nwant %d objects", len(got), len(want))
		for _, o := range want {
			if !slices.Contains(got, o) {
				t.Errorf("missing: %s", o)
			}
		}
		for _, o := range got {
			if !slices.Contains(want, o) {
				t.Errorf("extra: %s", o)
			}
		}
	}
}

func sessionCount(t *testing.T, s Store) int64 {
	t.Helper()
	_, n, err := s.ListSessions(context.Background(), store.SessionFilter{}, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOpen_StoresDoNotShareRows(t *testing.T) {
	open := func(path string) Store {
		s, err := Open(t, path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	file := filepath.Join(t.TempDir(), "a.db")
	used, other, onDisk := open(":memory:"), open(":memory:"), open(file)
	for _, s := range []Store{used, onDisk} {
		if _, err := s.CreateSession(context.Background(), "", "agent", "user"); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		s    Store
		want int64
	}{
		{"the store written to", used, 1},
		{"a store opened before the write", other, 0},
		{"a store opened after the write", open(":memory:"), 0},
		{"the same file opened again", open(file), 1},
		{"another file", open(filepath.Join(t.TempDir(), "b.db")), 0},
	} {
		if got := sessionCount(t, c.s); got != c.want {
			t.Errorf("%s has %d sessions, want %d", c.name, got, c.want)
		}
	}
}

// Tests may run in parallel, and each pooled connection of a store must see the
// same database.
func TestOpen_ConcurrentOpensAndWrites(t *testing.T) {
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			s, err := Open(t, ":memory:")
			if err != nil {
				t.Error(err)
				return
			}
			var in sync.WaitGroup
			for range 8 {
				in.Go(func() {
					if _, err := s.CreateSession(context.Background(), "", "agent", "user"); err != nil {
						t.Error(err)
					}
				})
			}
			in.Wait()
			if _, n, err := s.ListSessions(context.Background(), store.SessionFilter{}, 1, 0); err != nil || n != 8 {
				t.Errorf("sessions = %d, %v; want 8", n, err)
			}
		})
	}
	wg.Wait()
}

func TestOpen_BadPathIsAnErrorAndANilStore(t *testing.T) {
	t.Setenv(PostgresEnv, "") // a path is only a name there
	s, err := Open(t, filepath.Join(t.TempDir(), "missing", "a.db"))
	if err == nil || s != nil {
		t.Errorf("Open = %v, %v; want a nil store and an error", s, err)
	}
}
