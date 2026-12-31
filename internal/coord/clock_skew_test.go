package coord

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// skewedPool is a pool whose Postgres clock reads one hour behind this
// process's: a now() earlier in the search path than the built-in one. It
// stands in for a replica whose host clock runs an hour ahead of the database.
func skewedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := pgDSNFromEnv(t)
	ctx := context.Background()
	plain := freshReplicasTable(t, dsn)
	const schema = "coord_skewed_clock"
	t.Cleanup(func() { _, _ = plain.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })
	for _, q := range []string{
		`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`,
		`CREATE SCHEMA ` + schema,
		`CREATE FUNCTION ` + schema + `.now() RETURNS timestamptz LANGUAGE sql STABLE AS $$ SELECT pg_catalog.now() - interval '1 hour' $$`,
	} {
		if _, err := plain.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ", public, pg_catalog"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// A replica whose own clock runs ahead of the database neither reaps a replica
// that heartbeated a moment ago nor calls it dead.
func TestReplicaLiveness_IsJudgedByTheDatabaseClock(t *testing.T) {
	pool := skewedPool(t)
	ctx := context.Background()
	id := testReplicaID(t, "test-skew-")
	rs := NewReplicaStore(pool)
	if err := rs.Beat(ctx, id, "h", "v", "n", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM replicas WHERE id = $1`, id) })

	if alive, err := rs.IsReplicaAlive(ctx, id, 90*time.Second); err != nil || !alive {
		t.Errorf("IsReplicaAlive just after a heartbeat = %v, %v; want alive", alive, err)
	}
	if _, err := NewReplicasSweeper(pool, ReplicasSweeperConfig{StaleAfter: 90 * time.Second}).sweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var there bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM replicas WHERE id = $1)`, id).Scan(&there); err != nil || !there {
		t.Errorf("replica row after a sweep: present = %v, %v; want it kept", there, err)
	}

	// Stale by the database's clock is still stale.
	if _, err := pool.Exec(ctx, `UPDATE replicas SET last_heartbeat_at = now() - interval '10 minutes' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if alive, err := rs.IsReplicaAlive(ctx, id, 90*time.Second); err != nil || alive {
		t.Errorf("IsReplicaAlive 10 minutes after the last heartbeat = %v, %v; want dead", alive, err)
	}
}
