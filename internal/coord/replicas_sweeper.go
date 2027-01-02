package coord

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ReplicasSweeper closes the v0.12.1 + v0.12.2 crash-safety gaps by
// reaping replicas whose heartbeat has stopped. For each dead replica
// it:
//
//  1. Marks every runs row with replica_id = <dead> AND status = 'running'
//     — but not a paused one, which a resume pass re-dispatches —
//     as failed with error='owner replica died'. This finalises Phase 3
//     cross-replica cancel's "owner dead" handling without waiting for
//     a cancel request — operators see correct status on /v1/agents/{id}
//     and /v1/users/{user_id}/agents within one sweep tick.
//
//  2. Decrements user_quotas for every user who had a run on the dead
//     replica. Closes Phase 2's documented crash-safety gap: a replica
//     that crashed mid-run left its TryAcquire slot permanently
//     incremented. GREATEST(0, ...) prevents underflow when the slot
//     was already released by some other path.
//
//  3. Fails every runs row with replica_id = <dead> AND status = 'queued',
//     releasing its request and dedup keys: nothing else would start it.
//
//  4. DELETEs the replicas row so the next tick doesn't re-process.
//
// Runs only in cluster mode (started inside main.go's
// `if cfg.Env.ReplicaID != ""` block). Single-replica deployments
// don't need this — there is no "other replica" to die.
//
// Race with the existing heartbeat sweeper: the heartbeat sweeper
// marks stale runs failed by timeout (error='heartbeat timeout').
// Our quota-reap query filters on error='owner replica died' so we
// only decrement quotas for runs WE just marked. If the heartbeat
// sweeper raced ahead, the reap gives back nothing for those runs; the
// recount on every tick (reconcileQuotas) gives the slots back once the
// count has sat unchanged for its grace.
type ReplicasSweeper struct {
	pool       *pgxpool.Pool
	interval   time.Duration
	staleAfter time.Duration
	lock       *AdvisoryLock
	logger     *slog.Logger
	quotaGrace time.Duration
	replicaID  string
	// lastContact is when this process last reached Postgres from a tick, by
	// the wall clock: a suspended host's monotonic clock stands still. Run's
	// goroutine only.
	lastContact time.Time
}

// ReplicasSweeperConfig is the constructor input.
type ReplicasSweeperConfig struct {
	// Interval between sweeps. Default 60s.
	Interval time.Duration

	// StaleAfter is the cutoff: replicas with last_heartbeat_at
	// older than now() - StaleAfter are reaped. Default 90s = 3×
	// the 30s heartbeat interval. Keep the 3× relationship if the
	// heartbeat interval is ever made configurable.
	StaleAfter time.Duration

	// Lock is the optional cluster-wide singleton gate. Without it,
	// every replica's sweeper goroutine would run on every tick;
	// idempotent SQL keeps that correct but noisy. With it, only
	// the lock-holder sweeps per tick.
	Lock *AdvisoryLock

	// ReplicaID is this replica's own id: it sweeps only while its own
	// heartbeat is fresh. Empty skips that check.
	ReplicaID string

	// Logger receives sweep results and failures. Defaults to
	// slog.Default() when nil.
	Logger *slog.Logger

	// QuotaGrace is how long a per-user count must sit unchanged before the
	// recount may lower it (reconcileQuotas). Default 10 minutes.
	QuotaGrace time.Duration
}

const (
	defaultReplicasSweepInterval = 60 * time.Second
	defaultReplicasStaleAfter    = 90 * time.Second
)

// NewReplicasSweeper constructs a ReplicasSweeper. Pool is required.
// Other fields have sensible defaults.
func NewReplicasSweeper(pool *pgxpool.Pool, cfg ReplicasSweeperConfig) *ReplicasSweeper {
	if cfg.Interval <= 0 {
		cfg.Interval = defaultReplicasSweepInterval
	}
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = defaultReplicasStaleAfter
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.QuotaGrace <= 0 {
		cfg.QuotaGrace = defaultQuotaReconcileGrace
	}
	return &ReplicasSweeper{
		pool:       pool,
		interval:   cfg.Interval,
		staleAfter: cfg.StaleAfter,
		lock:       cfg.Lock,
		logger:     cfg.Logger,
		quotaGrace: cfg.QuotaGrace,
		replicaID:  cfg.ReplicaID,
	}
}

// Run drives the sweep ticker. Exits on ctx.Done.
//
// When Lock is set, each tick runs only on the replica that wins
// the advisory lock for that tick. When Lock is nil (test mode or
// single-replica), runs unconditionally.
func (s *ReplicasSweeper) Run(ctx context.Context) {
	// Boot has just reached Postgres (the migrations, the replica's claim).
	s.lastContact = time.Now().Round(0)
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.tick(ctx)
		}
	}
}

func (s *ReplicasSweeper) tick(ctx context.Context) {
	// Before the lock, so a replica that loses it keeps its own record of
	// contact and can judge when it wins.
	may, err := s.maySweep(ctx)
	if err != nil {
		s.logger.Warn("coord: replicas sweep: checking the database failed", "err", err)
		return
	}
	if !may {
		s.logger.Warn("coord: replicas sweep skipped: the database or this replica was away; the other replicas get one more interval to send a heartbeat")
		return
	}
	if s.lock == nil {
		if _, err := s.sweepOnce(ctx); err != nil {
			s.logger.Warn("coord: replicas sweep failed", "err", err)
		}
		return
	}
	acquired, err := s.lock.TryRun(ctx, LockKeyReplicasSweeper, func(ctx context.Context) error {
		_, swerr := s.sweepOnce(ctx)
		return swerr
	})
	if err != nil {
		s.logger.Warn("coord: replicas sweep: advisory lock failed", "err", err)
	}
	_ = acquired // silent on lost race
}

// maySweep reports whether a stale heartbeat means a dead replica now. After
// Postgres was away every row is stale, though every replica lives, and a
// sweep that comes before their next heartbeats would fail all their runs. So
// this process must have reached Postgres on its previous tick too, and its own
// heartbeat must have landed since.
func (s *ReplicasSweeper) maySweep(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	beating := true
	if err := s.pool.QueryRow(ctx, `
		SELECT $1 = '' OR EXISTS(SELECT 1 FROM replicas
		 WHERE id = $1 AND last_heartbeat_at >= now() - make_interval(secs => $2))
	`, s.replicaID, s.staleAfter.Seconds()).Scan(&beating); err != nil {
		return false, err
	}
	now := time.Now().Round(0)
	// One missed tick is a gap; with a long interval the stale window is not.
	gap := max(s.staleAfter, s.interval*3/2)
	steady := !s.lastContact.IsZero() && now.Sub(s.lastContact) <= gap
	s.lastContact = now
	return steady && beating, nil
}

// sweepOnce runs one full reap pass. Returns the number of replica
// rows DELETEd. Test helper that bypasses the ticker.
func (s *ReplicasSweeper) sweepOnce(ctx context.Context) (int, error) {
	// 30s upper bound so a stuck sweep doesn't pin a connection.
	swctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Step 1: identify stale replicas. The cutoff is Postgres's own now(), as
	// the heartbeats are: with this process's clock, a host running ahead
	// would reap every live replica and fail its runs.
	rows, err := s.pool.Query(swctx, `
		SELECT id FROM replicas WHERE last_heartbeat_at < now() - make_interval(secs => $1)
	`, s.staleAfter.Seconds())
	if err != nil {
		return 0, fmt.Errorf("query stale replicas: %w", err)
	}
	staleIDs := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan stale replica id: %w", err)
		}
		staleIDs = append(staleIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate stale replicas: %w", err)
	}
	reaped := 0
	for _, id := range staleIDs {
		if err := s.reapReplica(swctx, id); err != nil {
			// Continue on per-replica failure — partial success is
			// better than full abort. Next tick will retry the row.
			s.logger.Warn("coord: replicas sweep: reap replica failed", "replica", id, "err", err)
			continue
		}
		reaped++
	}
	// After the reap, so a dead replica's runs are already failed and its
	// slots given back by the reap's exact count before the recount looks.
	if _, err := s.reconcileQuotas(swctx); err != nil {
		return reaped, err
	}
	if err := purgeTenantRunCounts(swctx, s.pool, s.staleAfter); err != nil {
		return reaped, err
	}
	return reaped, nil
}

// reapReplica processes one dead replica row: mark runs failed,
// decrement user_quotas, fail its queued runs, delete the row.
func (s *ReplicasSweeper) reapReplica(ctx context.Context, replicaID string) error {
	// Step 2a: mark owned runs failed. Phase 3 gap closure.
	//
	// Not a PAUSED run (RFC ES F1): its loop parked at a clean boundary — at a
	// shutdown, or at a cluster pause the replica died in — and its row waits
	// for a resume pass to re-dispatch it on a live replica; a dead owner is
	// the case that pass exists for. Its row is left as it is, and so is the
	// per-user slot the dead replica took for it: the quota reap below counts
	// only the rows marked here, and the resume that claims the row gives the
	// slot back. A 'pausing' row is failed like a running one: nothing writes
	// that state any more, and no resume pass lists it, so sparing it would
	// strand it.
	markRes, err := s.pool.Exec(ctx, `
		UPDATE runs
		   SET status = 'failed',
		       completed_at = now(),
		       error = 'owner replica died',
		       stop_reason = 'replica_died'
		 WHERE replica_id = $1
		   AND status = 'running'
		   AND COALESCE(pause_state, 'running') <> 'paused'
	`, replicaID)
	if err != nil {
		return fmt.Errorf("mark runs failed: %w", err)
	}
	markedRuns := markRes.RowsAffected()
	if markedRuns > 0 {
		s.logger.Info("coord: replicas sweep: marked dead replica's runs failed", "replica", replicaID, "runs", markedRuns)
	}

	// The quota reap runs on every pass over the replica, not only the one
	// that marked its runs: it gives back each run's slot once (it clears
	// the run's user_slot in the same transaction as the decrement), so a
	// pass that repeats it gives back only what an earlier one could not. A
	// failed decrement keeps the replica row, so the next tick retries it;
	// deleting the row anyway used to drop those slots for good.
	if err := s.reapQuotas(ctx, replicaID); err != nil {
		return fmt.Errorf("quota reap: %w", err)
	}

	// Fail the dead replica's queued runs. Their waiters died with it, and
	// nothing else would ever start them: a booting replica restarts only the
	// rows stamped with its own id. Left queued they would also keep their
	// dedup keys, so a retry would be answered with a run that never moves.
	// They are ended as a queued run a restart cannot start again is ended,
	// with the request and the keys released so a retry runs the work.
	// Adopting them onto a live replica is not attempted: this sweeper holds
	// SQL only, not a queue to put them in. The error differs from the
	// running rows' on purpose — a queued run never took a run slot, and the
	// quota reap above counts the rows marked 'owner replica died'. This runs
	// after the quota reap and before the replica row goes: a failure here
	// keeps the row, so the next tick retries, without a second decrement.
	queuedRes, err := s.pool.Exec(ctx, `
		UPDATE runs
		   SET status = 'failed',
		       completed_at = now(),
		       error = 'owner replica died before the queued run started',
		       -- A walk waiting in its group (RFC JR): the one waited for there.
		       stop_reason = CASE WHEN EXISTS (SELECT 1 FROM walk_places p WHERE p.run_id = runs.id)
		                          THEN 'queue_lost' ELSE 'replica_died' END,
		       draft = NULL,
		       queued_input = NULL,
		       idempotency_key = NULL,
		       delivery_alt_key = NULL
		 WHERE replica_id = $1
		   AND status = 'queued'
	`, replicaID)
	if err != nil {
		return fmt.Errorf("fail queued runs: %w", err)
	}
	if n := queuedRes.RowsAffected(); n > 0 {
		s.logger.Info("coord: replicas sweep: failed dead replica's queued runs", "replica", replicaID, "queued", n)
	}

	// Step 2c: delete the replica row.
	if _, err := s.pool.Exec(ctx, `DELETE FROM replicas WHERE id = $1`, replicaID); err != nil {
		return fmt.Errorf("delete replica row: %w", err)
	}
	s.logger.Info("coord: replicas sweep: reaped replica", "replica", replicaID)
	return nil
}

// reapIncarnation reaps what an earlier process under the same replica id
// left behind, for a process that has just claimed the id (Heartbeat.Claim):
// its running runs started before startedBefore are failed as a dead
// replica's are, and their per-user slots given back by the quota reap. The
// replica row is the new process's and stays, and its queued runs stay too:
// the booting process queues them again (RestartQueuedRuns). A paused run is
// left for the resume pass, as reapReplica leaves it; so is a no-trace run,
// which FailLostNoTraceRuns ends with its own reason.
func (s *ReplicasSweeper) reapIncarnation(ctx context.Context, replicaID string, startedBefore time.Time) error {
	markRes, err := s.pool.Exec(ctx, `
		UPDATE runs
		   SET status = 'failed',
		       completed_at = now(),
		       error = 'owner replica died',
		       stop_reason = 'replica_died'
		 WHERE replica_id = $1
		   AND status = 'running'
		   AND COALESCE(pause_state, 'running') <> 'paused'
		   AND COALESCE(retention, '') <> 'none'
		   AND started_at < $2
	`, replicaID, startedBefore.UTC())
	if err != nil {
		return fmt.Errorf("mark the earlier process's runs failed: %w", err)
	}
	if n := markRes.RowsAffected(); n > 0 {
		s.logger.Warn("coord: replica restarted under the same id: failed the earlier process's runs", "replica", replicaID, "runs", n)
	}
	if err := s.reapQuotas(ctx, replicaID); err != nil {
		return fmt.Errorf("quota reap: %w", err)
	}
	return nil
}

// reapQuotas executes step 2b — per-user run count + per-user
// user_quotas decrement. Extracted from reapReplica so the
// markedRuns > 0 gate stays clean.
func (s *ReplicasSweeper) reapQuotas(ctx context.Context, replicaID string) error {
	// Reconcile per (tenant_id, user_id): the counter is now keyed by the
	// owning run's tenant (migration 0067), so the leaked-slot count must
	// be grouped and decremented on the same pair — grouping by bare
	// user_id would decrement the wrong tenant's row (or none) when two
	// tenants share a subject.
	// COALESCE(tenant_id, '') because runs.tenant_id is nullable (migration
	// 0036) while user_quotas.tenant_id is NOT NULL DEFAULT '' (0067): a run
	// with no tenant maps to the shared "" quota row. Without the coalesce a
	// NULL run tenant would GROUP as NULL and the decrement's `tenant_id = $1`
	// would never match (SQL NULL comparison), leaking the slot.
	//
	// Only the runs that took a slot count (RFC ES C4): a row records it in
	// user_slot (migration 0108). Sub-runs and runs admitted with the per-user
	// cap off took none, and counting them took back other runs' slots. A row
	// from before the column records nothing; only a top-level run can have
	// taken one.
	quotaRows, err := s.pool.Query(ctx, `
		SELECT COALESCE(tenant_id, '') AS tenant_id, user_id, COUNT(*) AS leaked
		  FROM runs
		 WHERE replica_id = $1
		   AND status = 'failed'
		   AND error = 'owner replica died'
		   AND user_id IS NOT NULL AND user_id != ''
		   AND (user_slot OR (user_slot IS NULL AND parent_run_id IS NULL))
		 GROUP BY COALESCE(tenant_id, ''), user_id
	`, replicaID)
	if err != nil {
		return fmt.Errorf("query quota reap: %w", err)
	}
	type reap struct {
		tenantID string
		userID   string
		leaked   int
	}
	var reaps []reap
	for quotaRows.Next() {
		var r reap
		if err := quotaRows.Scan(&r.tenantID, &r.userID, &r.leaked); err != nil {
			quotaRows.Close()
			return fmt.Errorf("scan quota reap row: %w", err)
		}
		reaps = append(reaps, r)
	}
	quotaRows.Close()
	if err := quotaRows.Err(); err != nil {
		return fmt.Errorf("iterate quota reap: %w", err)
	}
	var failed error
	for _, r := range reaps {
		if qerr := s.giveBackSlots(ctx, replicaID, r.tenantID, r.userID, r.leaked); qerr != nil {
			s.logger.Warn("coord: replicas sweep: quota decrement for user failed; kept for the next tick", "tenant", r.tenantID, "user", r.userID, "leaked", r.leaked, "err", qerr)
			failed = qerr
			continue
		}
		s.logger.Info("coord: replicas sweep: quota reap for user", "tenant", r.tenantID, "user", r.userID, "decremented", r.leaked)
	}
	return failed
}

// giveBackSlots decrements one user's count by the slots their runs on the
// dead replica held, and in the same transaction marks those runs as holding
// none (user_slot FALSE), so the reap query does not count them again. Both
// happen or neither does.
func (s *ReplicasSweeper) giveBackSlots(ctx context.Context, replicaID, tenantID, userID string, n int) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		UPDATE user_quotas
		   SET active_count = GREATEST(0, active_count - $3),
		       updated_at   = now()
		 WHERE tenant_id = $1 AND user_id = $2
	`, tenantID, userID, n); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE runs
		   SET user_slot = FALSE
		 WHERE replica_id = $1
		   AND status = 'failed'
		   AND error = 'owner replica died'
		   AND COALESCE(tenant_id, '') = $2 AND user_id = $3
		   AND (user_slot OR (user_slot IS NULL AND parent_run_id IS NULL))
	`, replicaID, tenantID, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
