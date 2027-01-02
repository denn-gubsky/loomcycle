package teststore

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store/postgres"
)

// PostgresEnv, when set, makes Open give Postgres stores: the URL of a server
// whose role may create databases, e.g. a throwaway container's. It is its own
// variable, not LOOMCYCLE_TEST_PG_DSN, which turns on the tests that use that
// one database directly.
const PostgresEnv = "LOOMCYCLE_TEST_STORE_PG_DSN"

// pgServer is the test server with one migrated database on it, which every
// test's own database is a copy of.
type pgServer struct {
	admin  *pgxpool.Pool
	dsn    *url.URL
	prefix string // names this process's databases
	n      atomic.Int64

	mu     sync.Mutex
	byPath map[string]string // a file path given to Open -> its database
}

var startPG = sync.OnceValues(func() (*pgServer, error) {
	u, err := url.Parse(os.Getenv(PostgresEnv))
	if err != nil {
		return nil, fmt.Errorf("%s is not a URL", PostgresEnv) // without err, which quotes the password
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(u.String())
	if err != nil {
		return nil, err
	}
	// Test processes share the server's connection limit.
	cfg.MaxConns = 4
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	srv := &pgServer{admin: admin, dsn: u, byPath: map[string]string{},
		prefix: "lctest_" + strings.ToLower(rand.Text()[:10])}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+srv.template()); err != nil {
		return nil, err
	}
	s, err := postgres.Open(ctx, postgres.Config{DSN: srv.dsnOf(srv.template()), MaxOpenConns: 2, AutoMigrate: true})
	if err != nil {
		return nil, err
	}
	// A database somebody is connected to cannot be copied.
	return srv, s.Close()
})

func (p *pgServer) template() string { return p.prefix + "_template" }

func (p *pgServer) dsnOf(db string) string {
	u := *p.dsn
	u.Path = "/" + db
	return u.String()
}

// database is the database Open(path) uses. fresh says this call created it.
func (p *pgServer) database(ctx context.Context, path string) (name string, fresh bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if db, ok := p.byPath[path]; ok {
		return db, false, nil
	}
	db := p.prefix + "_" + strconv.FormatInt(p.n.Add(1), 10)
	if _, err := p.admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{db}.Sanitize()+" TEMPLATE "+p.template()+" STRATEGY FILE_COPY"); err != nil {
		return "", false, err
	}
	if path != ":memory:" {
		p.byPath[path] = db
	}
	return db, true, nil
}

func (p *pgServer) drop(path, db string) {
	p.mu.Lock()
	if p.byPath[path] == db {
		delete(p.byPath, path)
	}
	p.mu.Unlock()
	// Dropping takes about 0.1 s and nothing waits for it. What is left when the
	// process ends goes away with the throwaway server.
	safego.Go(context.Background(), "teststore drop", func() {
		_, _ = p.admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{db}.Sanitize()+" WITH (FORCE)")
	})
}

func openPostgres(t testing.TB, path string) (Store, error) {
	t.Helper()
	srv, err := startPG()
	if err != nil {
		return nil, fmt.Errorf("teststore: postgres template: %w", err)
	}
	ctx := context.Background()
	db, fresh, err := srv.database(ctx, path)
	if err != nil {
		return nil, err
	}
	if fresh {
		t.Cleanup(func() { srv.drop(path, db) })
	}
	s, err := postgres.Open(ctx, postgres.Config{DSN: srv.dsnOf(db), MaxOpenConns: 8})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, nil
}
