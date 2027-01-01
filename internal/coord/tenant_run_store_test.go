package coord

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
)

// tenantReplica is a live replica's semaphore over the shared count.
func tenantReplica(t *testing.T, pool *pgxpool.Pool, name string, cap int) (string, *concurrency.Semaphore) {
	t.Helper()
	id := testReplicaID(t, name)
	if err := NewReplicaStore(pool).Beat(context.Background(), id, "h", "v", "nonce", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenant_run_counts WHERE replica_id = $1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM replicas WHERE id = $1`, id)
	})
	return id, concurrency.New(64, 500, 0).WithTenantGate(NewTenantRunStore(pool, id)).WithTenantCap(cap)
}

// Two replicas admitting the same tenant's runs at once stay within its cap,
// and every run gets its turn.
func TestTenantRuns_TwoReplicasNeverPassTheCap(t *testing.T) {
	pool := freshReplicasTable(t, pgDSNFromEnv(t))
	tenant := testReplicaID(t, "tenant-cap-")
	const cap = 3
	_, a := tenantReplica(t, pool, "test-tr-a-", cap)
	_, b := tenantReplica(t, pool, "test-tr-b-", cap)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var working, most atomic.Int64
	var wg sync.WaitGroup
	for range 20 {
		for _, s := range []*concurrency.Semaphore{a, b} {
			wg.Go(func() {
				end, err := s.Admit(ctx, concurrency.AdmitRequest{TenantID: tenant, UserID: "u"})
				if err != nil {
					t.Errorf("admit: %v", err)
					return
				}
				n := working.Add(1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				time.Sleep(20 * time.Millisecond)
				working.Add(-1)
				end()
			})
		}
	}
	wg.Wait()
	if most.Load() > cap {
		t.Errorf("%d runs of the tenant worked at once, cap %d", most.Load(), cap)
	}
	// The last writes are in the background.
	for left := 1; left > 0; time.Sleep(20 * time.Millisecond) {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM tenant_run_counts WHERE tenant_id = $1`, tenant).Scan(&left); err != nil {
			t.Fatalf("waiting for the tenant's rows to go: %v", err)
		}
	}
}

// A replica that is killed stops counting once the sweeper reaps it, and its
// rows are deleted.
func TestTenantRuns_ADeadReplicasRunsStopCounting(t *testing.T) {
	pool := freshReplicasTable(t, pgDSNFromEnv(t))
	ctx := context.Background()
	tenant := testReplicaID(t, "tenant-dead-")
	deadID, dead := tenantReplica(t, pool, "test-tr-dead-", 1)
	_, live := tenantReplica(t, pool, "test-tr-live-", 1)
	if _, err := dead.Admit(ctx, concurrency.AdmitRequest{TenantID: tenant}); err != nil {
		t.Fatal(err)
	}
	refused := func() bool {
		end, err := live.Admit(ctx, concurrency.AdmitRequest{TenantID: tenant, Reject: true})
		if err == nil {
			end()
		} else if !concurrency.IsTenantQuotaExhausted(err) {
			t.Fatal(err)
		}
		return err != nil
	}
	if !refused() {
		t.Fatal("the live replica did not see the other's run")
	}
	for _, q := range []string{
		`UPDATE replicas SET last_heartbeat_at = now() - interval '1 hour' WHERE id = $1`,
		`UPDATE tenant_run_counts SET updated_at = now() - interval '1 hour' WHERE replica_id = $1`,
	} {
		if _, err := pool.Exec(ctx, q, deadID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewReplicasSweeper(pool, ReplicasSweeperConfig{StaleAfter: 30 * time.Minute}).sweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if refused() {
		t.Error("the dead replica's run still counts")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tenant_run_counts WHERE replica_id = $1`, deadID).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d rows of the dead replica left (%v)", n, err)
	}
}
