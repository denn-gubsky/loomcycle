package postgres

import (
	"context"
	"strings"
	"testing"
)

// The stale-run sweep must find the running runs through runs_running instead of
// scanning every run ever made, and with a generic plan too: a parameter where
// the index's WHERE has a literal would lose the index there. The table is seeded
// and analyzed, so the planner chooses on real statistics.
func TestSweepStaleRuns_ReadsOnlyTheRunningRuns(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	ctx := context.Background()
	sess, _ := finishedRun(t, s)
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO runs (id, session_id, status, started_at)
		SELECT 'r_bulk_' || i, $1, CASE WHEN i % 1000 = 0 THEN 'running' ELSE 'completed' END, now()
		FROM generate_series(1, 20000) AS i`, sess.ID); err != nil {
		t.Fatalf("seed: %v", err)
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, q := range []string{`ANALYZE runs`, `SET plan_cache_mode = force_generic_plan`} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	defer func() { _, _ = conn.Exec(ctx, `RESET plan_cache_mode`) }()

	// PREPARE and EXECUTE, because EXPLAIN with bound parameters plans their values.
	if _, err := conn.Exec(ctx, "PREPARE sweep_stale AS "+sweepStaleRunsSQL); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.Exec(ctx, `DEALLOCATE sweep_stale`) }()
	rows, err := conn.Query(ctx, `EXPLAIN EXECUTE sweep_stale('failed', now(), 'heartbeat timeout', 'heartbeat_timeout', now())`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(plan, "\n"); !strings.Contains(got, "runs_running") {
		t.Errorf("the sweep does not use runs_running; plan:\n%s", got)
	}
}
