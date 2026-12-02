package coord

import (
	"context"
	"fmt"
	"time"
)

// defaultQuotaReconcileGrace is how long a user_quotas row must have gone
// unchanged, and how long ago a run must have ended, before the reconcile
// trusts the runs table over the count. It is longer than anything that
// legitimately holds a slot the runs table does not show: the gap between a
// TryAcquire and the run's row, a release still being retried
// (concurrency.releaseInBackground), and an LLM gateway call reserved under
// the user (it has no runs row; one held longer than this may be counted out,
// so the count can read low by that call until it ends — over-admission by
// one, never a lock-out).
const defaultQuotaReconcileGrace = 10 * time.Minute

// reconcileQuotas lowers every per-user count that is higher than the runs
// that can still hold one of its slots, and returns how many rows it lowered.
//
// It is the one path that repairs a count nothing else will: a release that
// failed for good, a replica restarted under the same id inside the stale
// window (its runs are failed by the heartbeat sweeper, which does not touch
// user_quotas), the heartbeat sweeper failing a dead replica's runs before
// the replicas sweeper counted them, and a quota reap whose decrement failed.
// Each leaves the count high and, at the cap, the user refused on every
// replica until someone edits the table (H-1 of the 2026-11-29 review).
//
// It only ever LOWERS a count, to the number of runs that may hold a slot —
// a superset on purpose (every queued top-level run, every running run that
// took one or may have, every such run that ended within the grace), so it
// errs on the side of leaving a count high. A row touched within the grace
// is skipped: an acquire or a release is under way. The check is repeated
// on the row as the UPDATE writes it, so an acquire that commits meanwhile
// wins.
func (s *ReplicasSweeper) reconcileQuotas(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `
		WITH held AS (
		  SELECT q.tenant_id, q.user_id, q.active_count AS was,
		         (SELECT COUNT(*) FROM runs r
		           WHERE COALESCE(r.tenant_id, '') = q.tenant_id
		             AND r.user_id = q.user_id
		             AND ((r.status = 'queued' AND r.parent_run_id IS NULL)
		               OR ((r.status = 'running' OR r.completed_at > now() - make_interval(secs => $1))
		                   AND (r.user_slot OR (r.user_slot IS NULL AND r.parent_run_id IS NULL))))
		         ) AS live
		    FROM user_quotas q
		   WHERE q.active_count > 0
		     AND q.updated_at < now() - make_interval(secs => $1)
		)
		UPDATE user_quotas q
		   SET active_count = held.live,
		       updated_at   = now()
		  FROM held
		 WHERE q.tenant_id = held.tenant_id AND q.user_id = held.user_id
		   AND q.active_count > held.live
		   AND q.updated_at < now() - make_interval(secs => $1)
		RETURNING q.tenant_id, q.user_id, held.was, held.live
	`, s.quotaGrace.Seconds())
	if err != nil {
		return 0, fmt.Errorf("reconcile user_quotas: %w", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var tenantID, userID string
		var was, live int64
		if err := rows.Scan(&tenantID, &userID, &was, &live); err != nil {
			return n, fmt.Errorf("scan reconciled user_quotas row: %w", err)
		}
		n++
		s.logger.Warn("coord: user_quotas reconcile: a per-user count was higher than the runs holding its slots; lowered it",
			"tenant", tenantID, "user", userID, "was", was, "now", live)
	}
	if err := rows.Err(); err != nil {
		return n, fmt.Errorf("iterate reconciled user_quotas: %w", err)
	}
	return n, nil
}
