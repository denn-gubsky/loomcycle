package coord

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// AdvisoryLock is the v0.12.4 Phase 5 singleton-sweeper coordinator.
// Wraps Postgres pg_try_advisory_lock so that across N replicas in a
// cluster, only one replica runs each sweeper tick — eliminating the
// N-times-per-tick log noise and concurrent DELETE pressure that
// every sweeper exhibited in Phases 1-4.
//
// Lock lifecycle (session-scoped):
//
//	pool.Acquire(ctx)   →  one *pgxpool.Conn pinned for the call
//	    pg_try_advisory_lock(key) → bool
//	    fn(ctx)                   ← runs only when lock is held
//	    pg_advisory_unlock(key)   ← always called via defer
//	conn.Release()       →  back to the pool; session stays alive
//
// CRITICAL: the lock is a session-level Postgres lock. It MUST stay
// on the same connection from acquire through unlock. Using pool.Exec
// for the lock + a separate pool.Exec for fn would let pgxpool hand
// you different connections, leaving the lock orphaned (released only
// on session close, which happens when the connection is closed —
// not when it returns to the pool). Always use the held *pgxpool.Conn.
//
// Crash safety: if the process crashes between TryLock and Unlock,
// the TCP connection closes and Postgres auto-releases the lock. No
// stuck-lock scenarios across replica crashes.
type AdvisoryLock struct {
	pool *pgxpool.Pool

	// slots limits how many ordinary jobs hold a connection at once; nil: no
	// limit but the pool's.
	slots chan struct{}
}

// ReserveForUrgent keeps two of the pool's connections for the sweepers that
// find dead replicas and dead runs. On a small pool a few long sweeps would
// otherwise hold every connection and keep those two waiting. Call it before
// the lock is used.
func (l *AdvisoryLock) ReserveForUrgent() {
	l.slots = make(chan struct{}, max(1, l.pool.Config().MaxConns-2))
}

func (l *AdvisoryLock) takeSlot(ctx context.Context, lockKey int64) (release func(), err error) {
	if l.slots == nil || lockKey == LockKeyHeartbeatSweeper || lockKey == LockKeyReplicasSweeper {
		return func() {}, nil
	}
	select {
	case l.slots <- struct{}{}:
		return func() { <-l.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// NewAdvisoryLock wraps a pgxpool for advisory-locked sweeper
// coordination. The pool is not owned; closing the lock does not
// close the pool.
func NewAdvisoryLock(pool *pgxpool.Pool) *AdvisoryLock {
	return &AdvisoryLock{pool: pool}
}

// TryRun attempts to acquire the named lock and runs fn under it.
// Returns:
//
//	(true,  nil)         → lock acquired, fn ran (fn's err if any is wrapped)
//	(false, nil)         → another replica holds the lock; silent skip
//	(_,     non-nil err) → infra failure (pool acquire, network); fn did not run
//
// Use the returned bool to discriminate the "expected lost race"
// case from the "broken infrastructure" case. Callers in main.go log
// only the err case; lost-race is silent (every other replica's
// every-tick would otherwise be noisy).
func (l *AdvisoryLock) TryRun(ctx context.Context, lockKey int64, fn func(ctx context.Context) error) (bool, error) {
	release, err := l.takeSlot(ctx, lockKey)
	if err != nil {
		return false, fmt.Errorf("advisory lock: wait for a turn: %w", err)
	}
	defer release()
	conn, err := l.pool.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("advisory lock: acquire conn: %w", err)
	}

	// pg_try_advisory_lock is non-blocking; cap the query itself to
	// 30s defensively in case the connection itself stalls.
	lockCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var acquired bool
	if err := conn.QueryRow(lockCtx, `SELECT pg_try_advisory_lock($1)`, lockKey).Scan(&acquired); err != nil {
		conn.Release()
		return false, fmt.Errorf("advisory lock: pg_try_advisory_lock(%d): %w", lockKey, err)
	}
	if !acquired {
		conn.Release()
		return false, nil
	}

	// Register defers in LIFO order — Release fires LAST so the
	// unlock query has a live connection (review-1 finding #1: the
	// original `defer conn.Release()` was registered first, which
	// meant unlock ran AFTER Release; pgx v5 panics on QueryRow
	// against a released connection, and the lock leaked until the
	// connection's TCP session closed).
	defer conn.Release()
	defer func() {
		// Fresh context for the unlock so a cancelled outer ctx does
		// not leave the lock held. 5s upper bound — pg_advisory_unlock
		// is fast.
		unlockCtx, unlockCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer unlockCancel()
		var unlocked bool
		if uerr := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock($1)`, lockKey).Scan(&unlocked); uerr != nil {
			// Log but do not propagate — the connection close on
			// Release will also drop the lock.
			slog.Warn("coord: advisory_unlock failed", "lock_key", lockKey, "err", uerr)
		}
		_ = unlocked
	}()

	fnErr := fn(ctx)
	return true, fnErr
}

// Sweeper lock keys. Each value is FNV-1a 64-bit of the
// human-readable sweeper name. Computed in init() once at process
// start so the values are stable across builds (FNV-1a is
// deterministic) without needing a manual cut-and-paste constant.
//
// When adding a new sweeper: append a new var entry below + bump
// the var-block size in init(). Never reuse a key for a different
// sweeper.
var (
	LockKeyHeartbeatSweeper  int64
	LockKeyMemorySweeper     int64
	LockKeyChannelsSweeper   int64
	LockKeyInterruptsSweeper int64
	LockKeyMetricsSweeper    int64
	// LockKeyMemoryChangesSweeper gates the RFC CD Part C change-feed retention
	// prune so one replica per cluster prunes per tick.
	LockKeyMemoryChangesSweeper int64
	// LockKeyChangeSubDelivery gates the RFC CD Part C (push) outbound
	// change-subscription delivery so ONE replica delivers per tick — the
	// persisted cursor is shared, so N replicas would double-deliver and race.
	LockKeyChangeSubDelivery int64
	// LockKeyDocumentSyncPush gates the RFC IC P4 change-driven document push,
	// so one replica reads the change feed and pushes per tick (its cursor is
	// shared, and two replicas would push the same document twice).
	LockKeyDocumentSyncPush    int64
	LockKeyDynamicAgentSweeper int64
	LockKeyReplicasSweeper     int64
	// LockKeyResumePausedRuns gates the one-shot boot-time re-dispatch of
	// pause_state='paused' runs (F42 / RFC X Phase 2) so exactly ONE replica
	// resurrects each paused run's loop in a cluster — not a periodic sweep.
	LockKeyResumePausedRuns int64
	// LockKeyOntologyIdentityPass gates the one-shot boot-time recording of each
	// tenant ontology's document id (RFC FY P2) so ONE replica runs it per boot.
	LockKeyOntologyIdentityPass int64
	// LockKeyEphemeralVolumeSweeper gates the RFC AH Phase 2b crash-recovery
	// sweep of ephemeral volumes whose owning run is terminal (not paused), so
	// only one replica per tick runs the fenced os.RemoveAll.
	LockKeyEphemeralVolumeSweeper int64
	// LockKeyUsageSweeper gates the RFC AV Phase 2b token-usage
	// rollup-and-prune, so only one replica per tick folds old
	// token_usage rows into usage_archive and deletes them.
	LockKeyUsageSweeper int64
	// LockKeyRetentionSweeper gates the RFC BM data-retention sweep, so only
	// one replica per tick exports + purges retired-and-old substrate def
	// versions (agent/skill/team/mcp_server/schedule/a2a/webhook/memory_backend).
	LockKeyRetentionSweeper int64
	// LockKeyHelpIndexReconcile gates the one-shot boot-time reconcile of the
	// help-topic search index (RFC BL P1) so exactly ONE replica re-embeds the
	// changed/new help sections into the reserved global namespace — not a
	// periodic sweep. The go:embed help corpus is immutable in-process, so this
	// runs once per boot; the content-hash gate makes an unchanged corpus a
	// zero-embed no-op even on the replica that wins the lock.
	LockKeyHelpIndexReconcile int64
	// LockKeyTeamConfigReconcile gates the one-shot boot-time write of the
	// yaml's teams into the store's shared tier (RFC GS P2) so ONE replica
	// writes them per boot; the others would write the same rows.
	LockKeyTeamConfigReconcile int64
	// LockKeyDeadLinkGC gates the dead-link reconciliation — the layer that
	// collects chunk references nothing can reach any more (a body whose chunk is
	// gone, an edge to a chunk that does not exist).
	//
	// ITS OWN KEY, deliberately, and this was a corrected design slip: the original
	// note put it on LockKeyMemorySweeper, which already belongs to the SQL-Memory
	// scope GC. Sharing a key does not serialise two subsystems politely — it makes
	// each tick of one starve the other, silently, and the symptom would be
	// "integrity ran less often than configured" with nothing to point at.
	//
	// Distinct from LockKeyRetentionSweeper for the same reason it is a distinct
	// subsystem: retention deletes REACHABLE data because an operator asked, and is
	// off by default; this deletes only the unreachable, and is always on.
	LockKeyDeadLinkGC int64
	// LockKeyMemoryPendingSweeper gates the prune of drained consolidation-queue
	// rows, so one replica per tick deletes them. Its own key rather than
	// LockKeyMemorySweeper's: sharing a key makes each subsystem's tick starve
	// the other's (see LockKeyDeadLinkGC).
	LockKeyMemoryPendingSweeper int64
	// LockKeyScheduleReconcile gates the scheduler's reconcile sweep (RFC DZ),
	// which finishes scheduled runs whose replica died before finishing them.
	// It saves the other replicas the query; correctness does not rest on it,
	// because a run's schedule_active_runs row is deleted once whoever tries.
	LockKeyScheduleReconcile int64
	// LockKeyExpiredTokenSweeper gates the hourly delete of token rows whose
	// fixed lifetime ran out long enough ago.
	LockKeyExpiredTokenSweeper int64
	// LockKeyUISessionSweeper gates the regular delete of Web UI session rows
	// that are revoked or expired (RFC FA §5).
	LockKeyUISessionSweeper int64
	// LockKeyAuthGateSweeper gates the hourly delete of the password gate's
	// dead invites and resets and its idle throttle counters (RFC FA P2).
	LockKeyAuthGateSweeper int64
	// LockKeyAuthLifecycleSweeper gates the hourly removal-policy tick (RFC
	// FA §3.7c): dormant users disabled, due removals unbound or erased.
	// One replica at a time, so a user is never unbound or erased twice
	// concurrently.
	LockKeyAuthLifecycleSweeper int64
	// LockKeyProjectionSweeper gates the document projection sweeper (RFC FQ
	// P2), which fits and places every scope's 3D chunk map. One replica at a
	// time: two concurrent refits of one scope would race for the same basis
	// version. Its own key, like LockKeyDeadLinkGC, so neither starves the other.
	LockKeyProjectionSweeper int64
	// LockKeyNodeStatsSweeper gates the node statistics sweeper (RFC GM P2.1),
	// which recomputes each tenant taxonomy's stale node rows. One replica at a
	// time, so two replicas do not recompute the same nodes in the same tick. Its
	// own key, so it neither starves nor is starved by the projection sweeper.
	LockKeyNodeStatsSweeper int64
	// LockKeyWorkspaceSweeper gates the RFC GW sweep of workspaces whose
	// owner run ended without the run-end release, and the marking of a gone
	// worker's rows lost, so one replica per tick tells a worker to remove a
	// directory. Its own key, apart from LockKeyEphemeralVolumeSweeper: the
	// two sweeps share nothing, and a shared key lets one starve the other.
	LockKeyWorkspaceSweeper int64
	// LockKeyDeletedSweeper gates the removal of deleted documents and chunks past
	// their retention window (RFC HW §3.4), so one replica per tick removes them.
	// Its own key: it runs whether or not the opt-in retention sweeper does.
	LockKeyDeletedSweeper int64
)

// TeamSubscriptionLockKey derives a team's subscription-sweep key from its
// DEF ID, so exactly one replica drives that team's entry Starter at a time.
//
// PER-DEF, and held for the WHOLE walk rather than just the decision to start
// one. A single process-wide key would make two subscribed teams collide every
// tick, and the loser would forfeit its cadence to whichever team the sweep
// reached first — the same trap MemoryConsolidatorLockKey documents below.
// Releasing before the walk finishes would be worse: the next tick would start
// a SECOND walk over the same source while the first still ran, and the two
// would compete for one cursor. That is not corruption (a channel cursor has no
// subscriber dimension, so each message still goes to exactly one reader) but
// it is a spend amplifier, which is the thing an autonomous subscriber must
// never be.
//
// The cost of holding it is one pinned pgx connection per team with work in
// flight. Bounded by the number of subscribed teams, and only while a walk is
// actually running — an idle team takes the lock, finds nothing, and releases
// within a query.
func TeamSubscriptionLockKey(defID string) int64 {
	return fnvKey("team_subscription:" + defID)
}

// MemoryConsolidatorLockKey derives the RFC BL P2 consolidation fan-out's
// advisory-lock key from the SCHEDULE DEF id, so only one replica per tick
// enumerates that schedule's targets and dispatches their runs.
//
// Distinct from the per-target lease the pass itself takes (Memory cursor_lease):
// the lease stops two passes fighting over one target, this stops N replicas each
// dispatching a full fan-out in the same tick — which would burn N× the tokens
// before the leases sorted it out.
//
// Per-def rather than one process-wide constant because consolidation schedules
// FAN OUT and an operator will have several — typically one per tenant. With a
// single shared key, two defs due in the same tick collide and the loser is
// skip-but-advanced, so it silently forfeits its whole cadence to whichever def
// the sweeper reached first. Keyed per def they are independent; the same def
// still admits exactly one replica.
func MemoryConsolidatorLockKey(defID string) int64 {
	return fnvKey("memory_consolidator:" + defID)
}

func init() {
	LockKeyHeartbeatSweeper = fnvKey("heartbeat_sweeper")
	LockKeyMemorySweeper = fnvKey("memory_sweeper")
	LockKeyChannelsSweeper = fnvKey("channels_sweeper")
	LockKeyInterruptsSweeper = fnvKey("interrupts_sweeper")
	LockKeyMetricsSweeper = fnvKey("metrics_sweeper")
	LockKeyMemoryChangesSweeper = fnvKey("memory_changes_sweeper")
	LockKeyChangeSubDelivery = fnvKey("change_sub_delivery")
	LockKeyDocumentSyncPush = fnvKey("document_sync_push")
	LockKeyDynamicAgentSweeper = fnvKey("dynamic_agent_sweeper")
	LockKeyReplicasSweeper = fnvKey("replicas_sweeper")
	LockKeyResumePausedRuns = fnvKey("resume_paused_runs")
	LockKeyEphemeralVolumeSweeper = fnvKey("ephemeral_volume_sweeper")
	LockKeyUsageSweeper = fnvKey("usage_sweeper")
	LockKeyRetentionSweeper = fnvKey("retention_sweeper")
	LockKeyHelpIndexReconcile = fnvKey("help_index_reconcile")
	LockKeyTeamConfigReconcile = fnvKey("team_config_reconcile")
	LockKeyDeadLinkGC = fnvKey("deadlink_gc")
	LockKeyMemoryPendingSweeper = fnvKey("memory_pending_sweeper")
	LockKeyScheduleReconcile = fnvKey("schedule_reconcile")
	LockKeyExpiredTokenSweeper = fnvKey("expired_token_sweeper")
	LockKeyUISessionSweeper = fnvKey("ui_session_sweeper")
	LockKeyAuthGateSweeper = fnvKey("auth_gate_sweeper")
	LockKeyAuthLifecycleSweeper = fnvKey("auth_lifecycle_sweeper")
	LockKeyProjectionSweeper = fnvKey("projection_sweeper")
	LockKeyNodeStatsSweeper = fnvKey("node_stats_sweeper")
	LockKeyWorkspaceSweeper = fnvKey("workspace_sweeper")
	LockKeyDeletedSweeper = fnvKey("deleted_sweeper")
	LockKeyOntologyIdentityPass = fnvKey("ontology_identity_pass")
}

// fnvKey hashes a sweeper-name string to a stable int64 lock key.
// FNV-1a 64-bit; the high bit's sign is irrelevant for Postgres
// pg_try_advisory_lock which accepts any int8.
func fnvKey(name string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return int64(h.Sum64()) //nolint:gosec // intentional uint64 → int64 reinterpretation
}
