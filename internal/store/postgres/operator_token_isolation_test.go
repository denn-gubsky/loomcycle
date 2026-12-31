package postgres

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The guarded retire holds whatever isolation level the database defaults to:
// under REPEATABLE READ a retire that waited for the lock would count from a
// snapshot older than the retire it waited for, and both would go through.
func TestOperatorTokenDefRetireKeepingAdmin_IgnoresTheDefaultIsolation(t *testing.T) {
	needsSettingsInTheDSN(t)
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s, ctx := fix.store.(*Store), context.Background()
	// Set on the pool, not in the DSN: the migration runner re-encodes that
	// and loses a value with a space.
	cfg := s.pool.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.pool.Close()
	s.pool = pool // fix.cleanup closes it
	var level string
	if err := s.pool.QueryRow(ctx, `SHOW default_transaction_isolation`).Scan(&level); err != nil || level != "repeatable read" {
		t.Fatalf("precondition: default isolation = %q (err %v), want repeatable read", level, err)
	}

	const tokens = 8
	for i := range tokens {
		id := fmt.Sprintf("ot-iso-%d", i)
		if _, err := s.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
			DefID: id, Name: id, TenantID: "acme", Subject: id, TokenHash: "hash-" + id, AllowedScopes: []string{"substrate:admin"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Hold the guard's lock until every retire waits for it.
	hold, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	if _, err := hold.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('loomcycle/operator-token-last-admin', 0))`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range tokens {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.OperatorTokenDefRetireKeepingAdmin(ctx, fmt.Sprintf("ot-iso-%d", i), time.Now().Add(-time.Second), store.TokenHashMatch{}); err != nil {
				t.Errorf("retire %d: %v", i, err)
			}
		}()
	}
	// Two waiters are enough for the race; the pool may not have room for all.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var waiting int
		if err := hold.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no two retires waited for the lock")
		}
	}
	if err := hold.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if n, err := s.OperatorTokenDefCountActiveAdmin(ctx); err != nil || n != 1 {
		t.Errorf("admin tokens left = %d (err %v), want exactly 1", n, err)
	}
}
