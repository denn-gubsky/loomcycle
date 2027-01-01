package coord

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TenantRunStore is the cluster's count of each tenant's working runs, table
// tenant_run_counts: one row per tenant and replica, which only that replica
// writes, always as an absolute number (concurrency.Semaphore's tenant cap).
// So nothing has to be given back for a replica that died: its rows stop
// counting when its row in replicas goes.
type TenantRunStore struct {
	pool      *pgxpool.Pool
	replicaID string
}

// NewTenantRunStore is this replica's view of the count. The pool is not owned.
func NewTenantRunStore(pool *pgxpool.Pool, replicaID string) *TenantRunStore {
	return &TenantRunStore{pool: pool, replicaID: replicaID}
}

// Clear deletes this replica's rows: at boot, before it takes a run, what an
// earlier process under the same id left.
func (s *TenantRunStore) Clear(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM tenant_run_counts WHERE replica_id = $1`, s.replicaID); err != nil {
		return fmt.Errorf("tenant_run_counts clear %s: %w", s.replicaID, err)
	}
	return nil
}

// TryAdmit implements concurrency's tenantGate. The sum and the write are one
// step for the tenant: a lock for the length of the transaction orders the
// replicas' admissions, and it is taken by a statement of its own, so the next
// one sees what the last holder committed.
func (s *TenantRunStore) TryAdmit(ctx context.Context, tenantID string, own, cap int, more, waits bool) (ok, othersWait bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('loomcycle/tenant-runs/' || $1::text, 0))`, tenantID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			WITH others AS (
				SELECT COALESCE(sum(c.active_count), 0) AS n, COALESCE(bool_or(c.waiting), FALSE) AS waiting
				  FROM tenant_run_counts c JOIN replicas r ON r.id = c.replica_id
				 WHERE c.tenant_id = $1 AND c.replica_id <> $2
			), fits AS (
				SELECT n + $3::int + 1 <= $4::int AS ok, waiting FROM others
			), wrote AS (
				INSERT INTO tenant_run_counts AS c (tenant_id, replica_id, active_count, waiting, updated_at)
				SELECT $1, $2, $3::int + ok::int, CASE WHEN ok THEN $5::bool ELSE $6::bool END, now() FROM fits
				ON CONFLICT (tenant_id, replica_id) DO UPDATE
				   SET active_count = EXCLUDED.active_count, waiting = EXCLUDED.waiting, updated_at = now()
			)
			SELECT ok, waiting FROM fits
		`, tenantID, s.replicaID, own, cap, more, waits).Scan(&ok, &othersWait)
	})
	if err != nil {
		return false, false, fmt.Errorf("tenant_run_counts admit: %w", err)
	}
	return ok, othersWait, nil
}

// Set implements concurrency's tenantGate.
func (s *TenantRunStore) Set(ctx context.Context, tenantID string, own int, waiting bool) error {
	var err error
	if own == 0 && !waiting {
		_, err = s.pool.Exec(ctx, `DELETE FROM tenant_run_counts WHERE tenant_id = $1 AND replica_id = $2`, tenantID, s.replicaID)
	} else {
		_, err = s.pool.Exec(ctx, `
			INSERT INTO tenant_run_counts (tenant_id, replica_id, active_count, waiting, updated_at)
			VALUES ($1, $2, $3, $4, now())
			ON CONFLICT (tenant_id, replica_id) DO UPDATE
			   SET active_count = EXCLUDED.active_count, waiting = EXCLUDED.waiting, updated_at = now()
		`, tenantID, s.replicaID, own, waiting)
	}
	if err != nil {
		return fmt.Errorf("tenant_run_counts write: %w", err)
	}
	return nil
}

// purgeTenantRunCounts deletes the rows of replicas that are gone. They count
// for nothing already; an age keeps the row of a replica that is just joining.
func purgeTenantRunCounts(ctx context.Context, pool *pgxpool.Pool, olderThan time.Duration) error {
	if _, err := pool.Exec(ctx, `
		DELETE FROM tenant_run_counts c
		 WHERE c.updated_at < now() - make_interval(secs => $1)
		   AND NOT EXISTS (SELECT 1 FROM replicas r WHERE r.id = c.replica_id)
	`, olderThan.Seconds()); err != nil {
		return fmt.Errorf("purge tenant_run_counts: %w", err)
	}
	return nil
}
