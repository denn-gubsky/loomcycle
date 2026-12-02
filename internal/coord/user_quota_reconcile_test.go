package coord

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// H-1 of the 2026-11-29 review: a cluster per-user count in user_quotas could
// stay too high for good, by four paths, and nothing recounted it. Each test
// leaks a slot by one path and asserts the sweeper gives it back.

// leakStamp is a per-test suffix for ids.
func leakStamp() string {
	return strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")
}

// ageQuota backdates a user's quota row past the reconcile grace, as a count
// nobody acquired or released against for that long.
func ageQuota(t *testing.T, pool *pgxpool.Pool, userID string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE user_quotas SET updated_at = now() - interval '1 hour' WHERE tenant_id = '' AND user_id = $1`, userID); err != nil {
		t.Fatalf("age quota: %v", err)
	}
}

// endRun marks a run ended long ago, as status with error.
func endRun(t *testing.T, pool *pgxpool.Pool, runID, status, errMsg string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE runs SET status = $2, error = $3, completed_at = now() - interval '1 hour', user_slot = TRUE WHERE id = $1`,
		runID, status, errMsg); err != nil {
		t.Fatalf("end run: %v", err)
	}
}

func markSlot(t *testing.T, pool *pgxpool.Pool, runID string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE runs SET user_slot = TRUE WHERE id = $1`, runID); err != nil {
		t.Fatalf("mark slot: %v", err)
	}
}

func quotaOf(t *testing.T, pool *pgxpool.Pool, userID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT active_count FROM user_quotas WHERE tenant_id = '' AND user_id = $1`, userID).Scan(&n); err != nil {
		t.Fatalf("read quota: %v", err)
	}
	return n
}

func seedFreshReplica(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO replicas (id, hostname, started_at, last_heartbeat_at, version) VALUES ($1, 'h', now(), now(), 'v')`, id); err != nil {
		t.Fatalf("seed fresh replica: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM replicas WHERE id = $1`, id) })
}

// Path 1: a run ended and its release failed (logged and dropped). The run
// row says it is over; the count still holds its slot.
func TestReplicasSweeper_ReconcileGivesBackASlotWhoseReleaseFailed(t *testing.T) {
	pool := freshUserQuotasPool(t, pgDSNFromEnv(t))
	sessionID := seedSession(t, pool)
	stamp := leakStamp()
	replicaID := testReplicaID(t, "test-rc-rel-")
	seedFreshReplica(t, pool, replicaID)
	userID := "u-rc-rel-" + stamp
	seedRun(t, pool, "r-rc-done-"+stamp, sessionID, replicaID, userID, "running")
	endRun(t, pool, "r-rc-done-"+stamp, "completed", "")
	seedRun(t, pool, "r-rc-live-"+stamp, sessionID, replicaID, userID, "running")
	markSlot(t, pool, "r-rc-live-"+stamp)
	seedUserQuota(t, pool, userID, 2)
	ageQuota(t, pool, userID)

	sw := NewReplicasSweeper(pool, ReplicasSweeperConfig{})
	if _, err := sw.sweepOnce(context.Background()); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if got := quotaOf(t, pool, userID); got != 1 {
		t.Errorf("quota = %d, want 1: the live run keeps its slot, the ended one's leaked slot comes back", got)
	}
}

// Path 2: a replica OOM-killed and restarted under the same id inside the
// stale window. Its row stays fresh, so it is never reaped; its runs are
// failed by the heartbeat sweeper, which does not touch user_quotas.
// Path 3 is the same rows reached by the race the sweeper's doc names: the
// heartbeat sweeper failed a dead replica's runs first, so the quota reap
// (which counts only 'owner replica died') skipped them.
func TestReplicasSweeper_ReconcileGivesBackSlotsOfRunsTheHeartbeatSweeperFailed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stale bool
	}{{"restarted-under-same-id", false}, {"heartbeat-sweeper-raced", true}} {
		t.Run(tc.name, func(t *testing.T) {
			pool := freshUserQuotasPool(t, pgDSNFromEnv(t))
			sessionID := seedSession(t, pool)
			stamp := leakStamp()
			replicaID := testReplicaID(t, "test-rc-hb-")
			if tc.stale {
				seedStaleReplica(t, pool, replicaID)
			} else {
				seedFreshReplica(t, pool, replicaID)
			}
			userID := "u-rc-hb-" + stamp
			for _, id := range []string{"r-hb1-" + stamp, "r-hb2-" + stamp} {
				seedRun(t, pool, id, sessionID, replicaID, userID, "running")
				endRun(t, pool, id, "failed", "heartbeat timeout")
			}
			seedUserQuota(t, pool, userID, 2)
			ageQuota(t, pool, userID)

			sw := NewReplicasSweeper(pool, ReplicasSweeperConfig{StaleAfter: 60 * time.Second})
			if _, err := sw.sweepOnce(context.Background()); err != nil {
				t.Fatalf("sweepOnce: %v", err)
			}
			if got := quotaOf(t, pool, userID); got != 0 {
				t.Errorf("quota = %d, want 0: both runs are over, so the user holds no slot", got)
			}
		})
	}
}

// Path 4: the quota reap's decrement failed. The replica row used to be
// deleted anyway, so no later tick tried again. It is kept now until the
// decrement succeeds, and the retry gives back each slot once.
func TestReplicasSweeper_QuotaReapKeepsTheReplicaUntilItsDecrementSucceeds(t *testing.T) {
	pool := freshUserQuotasPool(t, pgDSNFromEnv(t))
	sessionID := seedSession(t, pool)
	stamp := leakStamp()
	replicaID := testReplicaID(t, "test-rc-dec-")
	seedStaleReplica(t, pool, replicaID)
	userID := "u-rc-dec-" + stamp
	runID := "r-rc-dec-" + stamp
	seedRun(t, pool, runID, sessionID, replicaID, userID, "running")
	markSlot(t, pool, runID)
	seedUserQuota(t, pool, userID, 3)

	// Make the decrement for this user fail, as a lost connection would.
	ctx := context.Background()
	fn := "rc_fail_" + stamp
	trg := "rc_fail_trg_" + stamp
	if _, err := pool.Exec(ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected decrement failure'; END $$`); err != nil {
		t.Fatalf("create failing function: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS `+fn+`() CASCADE`) })
	if _, err := pool.Exec(ctx, `CREATE TRIGGER `+trg+` BEFORE UPDATE ON user_quotas FOR EACH ROW WHEN (OLD.user_id = '`+userID+`') EXECUTE FUNCTION `+fn+`()`); err != nil {
		t.Fatalf("create failing trigger: %v", err)
	}

	sw := NewReplicasSweeper(pool, ReplicasSweeperConfig{StaleAfter: 60 * time.Second})
	_, _ = sw.sweepOnce(ctx)
	var rows int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM replicas WHERE id = $1`, replicaID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("replica rows after a failed decrement = %d, want 1: the row must stay so the next tick retries", rows)
	}

	if _, err := pool.Exec(ctx, `DROP TRIGGER `+trg+` ON user_quotas`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	for i := 0; i < 2; i++ { // a second tick must not take a second slot
		if _, err := sw.sweepOnce(ctx); err != nil {
			t.Fatalf("sweepOnce #%d: %v", i+2, err)
		}
	}
	if got := quotaOf(t, pool, userID); got != 2 {
		t.Errorf("quota = %d, want 2: the dead run's slot given back exactly once", got)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM replicas WHERE id = $1`, replicaID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("replica rows = %d, want 0 once the decrement succeeded", rows)
	}
}

// The reconcile never lowers a count below the runs that may hold its slots,
// and leaves alone a row touched within the grace (an acquire whose run row
// is not written yet).
func TestReplicasSweeper_ReconcileLeavesLiveAndRecentCountsAlone(t *testing.T) {
	pool := freshUserQuotasPool(t, pgDSNFromEnv(t))
	sessionID := seedSession(t, pool)
	stamp := leakStamp()
	replicaID := testReplicaID(t, "test-rc-keep-")
	seedFreshReplica(t, pool, replicaID)

	// A user whose two slots are a running run and a queued one.
	busy := "u-rc-busy-" + stamp
	seedRun(t, pool, "r-rc-run-"+stamp, sessionID, replicaID, busy, "running")
	markSlot(t, pool, "r-rc-run-"+stamp)
	seedRun(t, pool, "r-rc-q-"+stamp, sessionID, replicaID, busy, "queued")
	seedUserQuota(t, pool, busy, 2)
	ageQuota(t, pool, busy)

	// A user who just acquired: no run row yet.
	fresh := "u-rc-fresh-" + stamp
	seedUserQuota(t, pool, fresh, 1)

	sw := NewReplicasSweeper(pool, ReplicasSweeperConfig{})
	if _, err := sw.sweepOnce(context.Background()); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	if got := quotaOf(t, pool, busy); got != 2 {
		t.Errorf("busy quota = %d, want 2: a running and a queued run hold their slots", got)
	}
	if got := quotaOf(t, pool, fresh); got != 1 {
		t.Errorf("fresh quota = %d, want 1: a count touched within the grace is not reconciled", got)
	}
}
