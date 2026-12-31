package coord

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A replica OOM-killed and restarted by its supervisor inside the stale
// window comes back under the same LOOMCYCLE_REPLICA_ID. Its row never went
// stale, so the replicas sweeper never reaped the dead process's runs or
// gave back their per-user slots (H-1, ruling R14 phase 2). The boot claim
// now writes a per-process nonce and reaps an earlier process's leftovers.

// seedHeldReplica is a replica row an earlier process under id left fresh,
// with its nonce (nil: a row an older binary wrote).
func seedHeldReplica(t *testing.T, pool *pgxpool.Pool, id string, nonce *string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO replicas (id, hostname, started_at, last_heartbeat_at, version, boot_nonce)
		 VALUES ($1, 'old-host', now() - interval '1 hour', now() - interval '5 seconds', 'old', $2)`, id, nonce); err != nil {
		t.Fatalf("seed held replica: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM replicas WHERE id = $1`, id) })
}

func runStatus(t *testing.T, pool *pgxpool.Pool, runID string) (status, errMsg string) {
	t.Helper()
	var e *string
	if err := pool.QueryRow(context.Background(), `SELECT status, error FROM runs WHERE id = $1`, runID).Scan(&status, &e); err != nil {
		t.Fatalf("read run %s: %v", runID, err)
	}
	if e != nil {
		errMsg = *e
	}
	return status, errMsg
}

func setRunCols(t *testing.T, pool *pgxpool.Pool, runID, set string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE runs SET `+set+` WHERE id = $1`, runID); err != nil {
		t.Fatalf("update run %s: %v", runID, err)
	}
}

func TestHeartbeatClaim_ReapsAnEarlierProcesssRunsAndSlots(t *testing.T) {
	for _, tc := range []struct {
		name  string
		nonce *string
	}{{"earlier-nonce", strPtr("earlier-process")}, {"row-from-an-older-binary", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			pool := freshUserQuotasPool(t, pgDSNFromEnv(t))
			sessionID := seedSession(t, pool)
			stamp := leakStamp()
			replicaID := testReplicaID(t, "test-inc-")
			seedHeldReplica(t, pool, replicaID, tc.nonce)
			userID := "u-inc-" + stamp

			running, paused, queued, notrace := "r-inc-run-"+stamp, "r-inc-park-"+stamp, "r-inc-q-"+stamp, "r-inc-nt-"+stamp
			for _, r := range []struct{ id, status, set string }{
				{running, "running", "user_slot = TRUE, started_at = now() - interval '10 minutes'"},
				{paused, "running", "user_slot = TRUE, pause_state = 'paused', started_at = now() - interval '10 minutes'"},
				{queued, "queued", "started_at = now() - interval '10 minutes'"},
				{notrace, "running", "user_slot = TRUE, retention = 'none', started_at = now() - interval '10 minutes'"},
			} {
				seedRun(t, pool, r.id, sessionID, replicaID, userID, r.status)
				setRunCols(t, pool, r.id, r.set)
			}
			seedUserQuota(t, pool, userID, 4)

			hb := NewHeartbeat(NewReplicaStore(pool), HeartbeatConfig{ReplicaID: replicaID, Hostname: "new-host", Version: "new"})
			if err := hb.Claim(context.Background(), time.Now()); err != nil {
				t.Fatalf("Claim: %v", err)
			}

			if st, e := runStatus(t, pool, running); st != "failed" || e != "owner replica died" {
				t.Errorf("the earlier process's running run: %s %q, want failed 'owner replica died'", st, e)
			}
			if st, _ := runStatus(t, pool, paused); st != "running" {
				t.Errorf("a paused run: %s, want left for the resume pass", st)
			}
			if st, _ := runStatus(t, pool, queued); st != "queued" {
				t.Errorf("a queued run: %s, want left for the queue restart", st)
			}
			if st, _ := runStatus(t, pool, notrace); st != "running" {
				t.Errorf("a no-trace run: %s, want left for FailLostNoTraceRuns", st)
			}
			if got := quotaOf(t, pool, userID); got != 3 {
				t.Errorf("quota = %d, want 3: the reaped run's slot given back", got)
			}
			var nonce, host string
			var startedAt time.Time
			if err := pool.QueryRow(context.Background(), `SELECT boot_nonce, hostname, started_at FROM replicas WHERE id = $1`, replicaID).Scan(&nonce, &host, &startedAt); err != nil {
				t.Fatal(err)
			}
			if nonce != hb.cfg.Nonce || host != "new-host" || time.Since(startedAt) > time.Minute {
				t.Errorf("row after claim: nonce %q host %q started %v; want this process's", nonce, host, startedAt)
			}
		})
	}
}

// A run this process started (after startedBefore) is never the earlier
// process's, and a claim on an id nobody held reaps nothing.
func TestHeartbeatClaim_LeavesRunsThisProcessStarted(t *testing.T) {
	pool := freshUserQuotasPool(t, pgDSNFromEnv(t))
	sessionID := seedSession(t, pool)
	stamp := leakStamp()
	replicaID := testReplicaID(t, "test-inc-own-")
	seedHeldReplica(t, pool, replicaID, strPtr("earlier-process"))
	userID := "u-inc-own-" + stamp
	own := "r-inc-own-" + stamp
	seedRun(t, pool, own, sessionID, replicaID, userID, "running")
	setRunCols(t, pool, own, "user_slot = TRUE, started_at = now()")
	seedUserQuota(t, pool, userID, 1)

	hb := NewHeartbeat(NewReplicaStore(pool), HeartbeatConfig{ReplicaID: replicaID})
	if err := hb.Claim(context.Background(), time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if st, _ := runStatus(t, pool, own); st != "running" {
		t.Errorf("a run started after the cutoff: %s, want running", st)
	}
	if got := quotaOf(t, pool, userID); got != 1 {
		t.Errorf("quota = %d, want 1", got)
	}

	fresh := testReplicaID(t, "test-inc-new-")
	hb2 := NewHeartbeat(NewReplicaStore(pool), HeartbeatConfig{ReplicaID: fresh})
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM replicas WHERE id = $1`, fresh) })
	previous, err := NewReplicaStore(pool).Claim(context.Background(), fresh, "h", "v", hb2.cfg.Nonce, "", 0)
	if err != nil || previous {
		t.Errorf("claim of an unheld id: previous=%v err=%v, want false nil", previous, err)
	}
}

// Once a later process has claimed the id, the earlier one's beats do not
// refresh the row and its shutdown does not delete it.
func TestHeartbeat_AnEarlierProcessNeitherRefreshesNorDeletesTheNewRow(t *testing.T) {
	pool := freshUserQuotasPool(t, pgDSNFromEnv(t))
	store := NewReplicaStore(pool)
	id := testReplicaID(t, "test-inc-take-")
	ctx := context.Background()
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM replicas WHERE id = $1`, id) })
	if _, err := store.Claim(ctx, id, "h", "v", "older", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Claim(ctx, id, "h", "v", "newer", "", 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Beat(ctx, id, "h", "v", "older", ""); !errors.Is(err, ErrReplicaTakenOver) {
		t.Errorf("the earlier process's beat: %v, want ErrReplicaTakenOver", err)
	}
	if err := store.DeleteReplica(ctx, id, "older"); err != nil {
		t.Fatal(err)
	}
	var nonce string
	if err := pool.QueryRow(ctx, `SELECT boot_nonce FROM replicas WHERE id = $1`, id).Scan(&nonce); err != nil {
		t.Fatalf("the newer process's row is gone after the earlier one's shutdown: %v", err)
	}
	if nonce != "newer" {
		t.Errorf("boot_nonce = %q, want newer", nonce)
	}
	if err := store.Beat(ctx, id, "h", "v", "newer", ""); err != nil {
		t.Errorf("the newer process's beat: %v", err)
	}
}

// TestHeartbeat_ATakenOverIdStopsAdmissionOnce: when a later process claims
// the id, the earlier one's heartbeat calls OnTakenOver (boot: stop admitting
// new runs) once, however many beats follow, and does not delete the newer
// row when it stops.
func TestHeartbeat_ATakenOverIdStopsAdmissionOnce(t *testing.T) {
	pool := freshUserQuotasPool(t, pgDSNFromEnv(t))
	store := NewReplicaStore(pool)
	id := testReplicaID(t, "test-inc-stop-")
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM replicas WHERE id = $1`, id) })
	var calls atomic.Int32
	hb := NewHeartbeat(store, HeartbeatConfig{ReplicaID: id, Interval: 10 * time.Millisecond, OnTakenOver: func() { calls.Add(1) }})
	if err := hb.Claim(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { hb.Run(ctx); close(done) }()
	time.Sleep(50 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Fatalf("OnTakenOver called %d times while this process held the id", n)
	}
	if _, err := store.Claim(context.Background(), id, "h", "v", "a-later-process", "", 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond) // many beats
	cancel()
	<-done
	if n := calls.Load(); n != 1 {
		t.Errorf("OnTakenOver called %d times, want once", n)
	}
	var nonce string
	if err := pool.QueryRow(context.Background(), `SELECT boot_nonce FROM replicas WHERE id = $1`, id).Scan(&nonce); err != nil || nonce != "a-later-process" {
		t.Errorf("the later process's row after the earlier one stopped: nonce %q err %v", nonce, err)
	}
}

func strPtr(s string) *string { return &s }
