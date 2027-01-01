package coord

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Replica is one row from the replicas heartbeat table.
type Replica struct {
	ID              string    `json:"id"`
	Hostname        string    `json:"hostname"`
	StartedAt       time.Time `json:"started_at"`
	LastHeartbeatAt time.Time `json:"last_heartbeat_at"`
	Version         string    `json:"version"`
}

// ReplicaStore is read/write access to the v0.12.0 replicas table.
// Takes a *pgxpool.Pool directly — bypasses the store.Store interface
// because the table is Postgres-specific (SQLite refuses to start in
// cluster mode).
type ReplicaStore struct {
	pool *pgxpool.Pool
}

// NewReplicaStore wraps an existing pgxpool. The pool is not owned;
// closing ReplicaStore does not close the pool.
func NewReplicaStore(pool *pgxpool.Pool) *ReplicaStore {
	return &ReplicaStore{pool: pool}
}

// ErrReplicaTakenOver is Beat's answer when the replica id's row carries
// another process's boot nonce: a later process claimed the same id, so this
// one is no longer its owner.
var ErrReplicaTakenOver = errors.New("replica id claimed by another process")

// ErrSessionLockMismatch refuses a claim that would lock sessions in another
// way than the live replicas do: neither side would see the other's locks, and
// two replicas could run a turn of one session at once.
var ErrSessionLockMismatch = errors.New("the cluster's live replicas lock sessions in another way")

// claimLockKey makes claims take turns, so two replicas that start at once with
// different session locks see each other. Transaction-scoped.
var claimLockKey = fnvKey("replica_claim")

// LiveSessionLock is how the live replicas other than id lock sessions, ""
// when there is none. Live is a heartbeat within staleAfter.
func (s *ReplicaStore) LiveSessionLock(ctx context.Context, id string, staleAfter time.Duration) (string, error) {
	return liveSessionLock(ctx, s.pool, id, staleAfter)
}

func liveSessionLock(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string, staleAfter time.Duration) (string, error) {
	if staleAfter <= 0 {
		staleAfter = defaultReplicasStaleAfter
	}
	var lock string
	err := q.QueryRow(ctx, `
		SELECT COALESCE(session_lock, $3) FROM replicas
		 WHERE id <> $1 AND last_heartbeat_at > now() - make_interval(secs => $2)
		 ORDER BY started_at LIMIT 1`, id, staleAfter.Seconds(), SessionLockAdvisory).Scan(&lock)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the live replicas' session lock: %w", err)
	}
	return lock, nil
}

// Claim registers this process as the replica's current incarnation: it
// writes the row with this process's boot nonce, hostname and version, and
// restarts started_at. It reports whether a row was already there carrying a
// different nonce (or none — a row an older binary wrote): an earlier process
// under the same id, which did not shut down cleanly (a clean stop deletes
// the row). Read and write are one transaction, so two processes claiming one
// id at once see each other. sessionLock is how it locks sessions ("" is
// advisory); other than the live replicas' it is ErrSessionLockMismatch.
func (s *ReplicaStore) Claim(ctx context.Context, id, hostname, version, nonce, sessionLock string, staleAfter time.Duration) (previous bool, err error) {
	if id == "" || nonce == "" {
		return false, errors.New("replica id and boot nonce are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("claim replica %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if sessionLock == "" {
		sessionLock = SessionLockAdvisory
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, claimLockKey); err != nil {
		return false, fmt.Errorf("claim replica %s: %w", id, err)
	}
	live, err := liveSessionLock(ctx, tx, id, staleAfter)
	if err != nil {
		return false, fmt.Errorf("claim replica %s: %w", id, err)
	}
	if live != "" && live != sessionLock {
		return false, fmt.Errorf("claim replica %s: %w: %s there, %s here", id, ErrSessionLockMismatch, live, sessionLock)
	}
	var held *string
	switch err := tx.QueryRow(ctx, `SELECT boot_nonce FROM replicas WHERE id = $1 FOR UPDATE`, id).Scan(&held); {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return false, fmt.Errorf("claim replica %s: %w", id, err)
	default:
		previous = held == nil || *held != nonce
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO replicas (id, hostname, version, started_at, last_heartbeat_at, boot_nonce, session_lock)
		VALUES ($1, $2, $3, now(), now(), $4, $5)
		ON CONFLICT (id) DO UPDATE SET
		  hostname = EXCLUDED.hostname, version = EXCLUDED.version,
		  started_at = now(), last_heartbeat_at = now(), boot_nonce = EXCLUDED.boot_nonce,
		  session_lock = EXCLUDED.session_lock
	`, id, hostname, version, nonce, sessionLock); err != nil {
		return false, fmt.Errorf("claim replica %s: %w", id, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("claim replica %s: %w", id, err)
	}
	return previous, nil
}

// Beat is the periodic heartbeat write of the incarnation holding nonce. It
// bumps last_heartbeat_at, and re-inserts the row when it is gone (the
// replicas sweeper may delete a row whose heartbeats were late). When the row
// carries another nonce it writes nothing and returns ErrReplicaTakenOver:
// the newer claim keeps the id.
func (s *ReplicaStore) Beat(ctx context.Context, id, hostname, version, nonce, sessionLock string) error {
	if id == "" || nonce == "" {
		return errors.New("replica id and boot nonce are required")
	}
	if sessionLock == "" {
		sessionLock = SessionLockAdvisory
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO replicas (id, hostname, version, started_at, last_heartbeat_at, boot_nonce, session_lock)
		VALUES ($1, $2, $3, now(), now(), $4, $5)
		ON CONFLICT (id) DO UPDATE SET last_heartbeat_at = now()
		  WHERE replicas.boot_nonce = EXCLUDED.boot_nonce
	`, id, hostname, version, nonce, sessionLock)
	if err != nil {
		return fmt.Errorf("heartbeat replica %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrReplicaTakenOver
	}
	return nil
}

// DeleteReplica removes the row of the incarnation holding nonce. Called on
// graceful shutdown; a row a later process claimed under the same id is left
// in place.
func (s *ReplicaStore) DeleteReplica(ctx context.Context, id, nonce string) error {
	if id == "" {
		return errors.New("replica id is empty")
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM replicas WHERE id = $1 AND boot_nonce = $2`, id, nonce)
	if err != nil {
		return fmt.Errorf("delete replica %s: %w", id, err)
	}
	return nil
}

// IsReplicaAlive returns true when the replica's last_heartbeat_at
// is within staleThreshold of now, both by Postgres's clock (the one
// heartbeats are written with). Returns false + nil error when
// the row doesn't exist (never-seen replica is treated as dead).
// Used by Phase 3's CancelCoordinator to short-circuit broadcast
// when the owning replica is known dead — saves a 5s ack-timeout
// wait by going straight to "mark run failed" instead.
func (s *ReplicaStore) IsReplicaAlive(ctx context.Context, id string, staleThreshold time.Duration) (bool, error) {
	if id == "" {
		return false, nil
	}
	var alive bool
	err := s.pool.QueryRow(ctx,
		`SELECT last_heartbeat_at > now() - make_interval(secs => $2) FROM replicas WHERE id = $1`,
		id, staleThreshold.Seconds(),
	).Scan(&alive)
	if err != nil {
		// pgx.ErrNoRows means the replica row never existed (e.g. it
		// crashed before its first heartbeat upsert, or the table was
		// manually cleaned). Treat as dead.
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("IsReplicaAlive %s: %w", id, err)
	}
	return alive, nil
}

// ListReplicas returns every row, ordered by started_at ascending.
// Backs the /healthz cluster view + Phase 7's /ui/cluster admin page.
func (s *ReplicaStore) ListReplicas(ctx context.Context) ([]Replica, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, hostname, started_at, last_heartbeat_at, version
		FROM replicas
		ORDER BY started_at ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list replicas: %w", err)
	}
	defer rows.Close()
	var out []Replica
	for rows.Next() {
		var r Replica
		if err := rows.Scan(&r.ID, &r.Hostname, &r.StartedAt, &r.LastHeartbeatAt, &r.Version); err != nil {
			return nil, fmt.Errorf("scan replica row: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate replicas: %w", err)
	}
	return out, nil
}

// HeartbeatConfig configures the periodic upsert loop.
type HeartbeatConfig struct {
	ReplicaID string
	Hostname  string
	Version   string

	// Nonce names this process's incarnation of ReplicaID (the row's
	// boot_nonce). Random per process; NewHeartbeat makes one when empty.
	Nonce string

	// SessionLock is how this replica locks sessions, recorded on its row;
	// empty is advisory.
	SessionLock string

	// StaleAfter is how old another replica's heartbeat may be for it to count
	// as live when SessionLock is compared. Default 90s, as the sweeper's.
	StaleAfter time.Duration

	// OnTakenOver, when set, is called once, the first time a beat finds
	// that another process claimed ReplicaID, or a late claim that the live
	// replicas lock sessions in another way: boot wires it to stop this
	// process admitting new runs. Called from the heartbeat goroutine.
	OnTakenOver func()

	// Interval between heartbeats. Default 30s. The Phase 5 replicas
	// sweeper marks rows stale at ~2× this interval, so shortening it
	// here also shortens dead-replica detection latency.
	Interval time.Duration

	// ShutdownTimeout caps the DELETE issued on graceful shutdown.
	// Default 5s. A separate context is used so the parent ctx (which
	// is already cancelled at this point) doesn't prevent the cleanup.
	ShutdownTimeout time.Duration
}

const (
	defaultHeartbeatInterval = 30 * time.Second
	defaultShutdownTimeout   = 5 * time.Second
	beatTimeout              = 10 * time.Second
)

// Heartbeat is the background goroutine that keeps this replica's row
// current. Owns the boot claim, the upsert tick and the shutdown DELETE.
type Heartbeat struct {
	store *ReplicaStore
	cfg   HeartbeatConfig
	// claimed: this process has claimed the id (Claim, or Run's first beat).
	// Read and written only by Claim before Run starts, then by Run's
	// goroutine; superviseLoop restarts Run on the same goroutine's successor
	// after it returned, so the two never overlap.
	claimed bool
	// takenOver: a beat found another process's nonce. Sticky: the process
	// stops admitting runs for good, so it keeps saying why — at once, then
	// every takenOverLogEvery beats.
	takenOver      bool
	mismatched     bool // a late claim found ErrSessionLockMismatch
	takenOverBeats int
}

// takenOverLogEvery is how many beats pass between the repeated error logs of
// a process whose replica id another process claimed: five minutes at the
// default 30 s interval.
const takenOverLogEvery = 10

func NewHeartbeat(store *ReplicaStore, cfg HeartbeatConfig) *Heartbeat {
	if cfg.Interval == 0 {
		cfg.Interval = defaultHeartbeatInterval
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = defaultShutdownTimeout
	}
	if cfg.Nonce == "" {
		cfg.Nonce = newBootNonce()
	}
	return &Heartbeat{store: store, cfg: cfg}
}

// newBootNonce is 16 random bytes in hex. A read failure from crypto/rand
// falls back to the clock: the nonce only has to differ from the last
// process's, never to be secret.
func newBootNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("t%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// Claim takes the replica id for this process at boot, and reaps what an
// earlier process under the same id left behind: a replica OOM-killed and
// restarted by its supervisor inside the stale window keeps a fresh row, so
// the replicas sweeper never reaps it, and its runs' per-user slots stayed
// counted (H-1 of the 2026-11-29 review). Its running runs started before
// startedBefore (this process's start) are failed as 'owner replica died' and
// their slots given back, as the sweeper does for a dead replica.
//
// It must run before this process starts, resumes or re-queues any run: a
// paused run is left for the resume pass, and a queued one for the queue
// restart, but a run this process had already resumed would read as the
// earlier process's. Boot calls it synchronously, ahead of both. A no-trace
// run is left too: FailLostNoTraceRuns ends it with its own reason and
// releases its keys; the slot recount gives its slot back.
func (h *Heartbeat) Claim(ctx context.Context, startedBefore time.Time) error {
	previous, err := h.store.Claim(ctx, h.cfg.ReplicaID, h.cfg.Hostname, h.cfg.Version, h.cfg.Nonce, h.cfg.SessionLock, h.cfg.StaleAfter)
	if err != nil {
		return err
	}
	h.claimed = true
	if !previous {
		return nil
	}
	slog.Warn("coord: replica id was held by an earlier process that did not stop cleanly; reaping its runs and per-user slots", "replica", h.cfg.ReplicaID)
	sw := NewReplicasSweeper(h.store.pool, ReplicasSweeperConfig{})
	return sw.reapIncarnation(ctx, h.cfg.ReplicaID, startedBefore)
}

// beat is one heartbeat write. A process whose boot Claim failed claims at
// its first beat instead, without the reap: by then it may have resumed runs
// of its own that the reap would take for the earlier process's. Those are
// left to the run-heartbeat sweeper and the slot recount.
func (h *Heartbeat) beat(ctx context.Context) {
	// Bounded, or a write left hanging on a connection that died with the
	// database holds up the heartbeats that would follow its return.
	ctx, cancel := context.WithTimeout(ctx, beatTimeout)
	defer cancel()
	if !h.claimed {
		previous, err := h.store.Claim(ctx, h.cfg.ReplicaID, h.cfg.Hostname, h.cfg.Version, h.cfg.Nonce, h.cfg.SessionLock, h.cfg.StaleAfter)
		if errors.Is(err, ErrSessionLockMismatch) {
			slog.Error("coord: this replica admits no new runs: cluster.session_lock differs from the live replicas'", "replica", h.cfg.ReplicaID, "err", err)
			if !h.mismatched && h.cfg.OnTakenOver != nil {
				h.cfg.OnTakenOver()
			}
			h.mismatched = true
			return
		}
		if err != nil {
			slog.Warn("coord: replica claim failed (will retry)", "replica", h.cfg.ReplicaID, "err", err, "retry_in", h.cfg.Interval.String())
			return
		}
		h.claimed = true
		if previous {
			slog.Warn("coord: replica id claimed late from an earlier process; its runs are left to the heartbeat sweeper and its slots to the recount", "replica", h.cfg.ReplicaID)
		}
		return
	}
	err := h.store.Beat(ctx, h.cfg.ReplicaID, h.cfg.Hostname, h.cfg.Version, h.cfg.Nonce, h.cfg.SessionLock)
	switch {
	case errors.Is(err, ErrReplicaTakenOver):
		h.noteTakenOver()
	case err != nil:
		slog.Warn("coord: replica upsert failed (will retry)", "err", err, "retry_in", h.cfg.Interval.String())
	}
}

// noteTakenOver handles a beat that found another process's nonce on the id.
// The first time it stops this process admitting runs (OnTakenOver); its runs
// in flight finish. There is no way back short of a restart: the two
// processes would otherwise trade the id and both admit, which is the state
// this guards against. The error repeats every takenOverLogEvery beats.
func (h *Heartbeat) noteTakenOver() {
	first := !h.takenOver
	h.takenOver = true
	if first || h.takenOverBeats%takenOverLogEvery == 0 {
		slog.Error("coord: another process claimed this replica's LOOMCYCLE_REPLICA_ID; this process admits no new runs until it is restarted with a unique id (its runs in flight finish)",
			"replica", h.cfg.ReplicaID)
	}
	h.takenOverBeats++
	if first && h.cfg.OnTakenOver != nil {
		h.cfg.OnTakenOver()
	}
}

// Run blocks until ctx is cancelled. Beats immediately, then every
// cfg.Interval. On ctx.Done, issues a final DELETE of this incarnation's row
// with its own cfg.ShutdownTimeout context (the parent ctx is cancelled by
// then).
//
// A failed beat logs a warning and continues — a stale row will be reaped by
// the Phase 5 sweeper. A failed final DELETE logs but does not propagate; the
// row will likewise age out via the sweeper.
func (h *Heartbeat) Run(ctx context.Context) {
	// First beat: synchronous, before the ticker starts. Ensures the row is
	// visible in /healthz immediately on boot.
	h.beat(ctx)
	t := time.NewTicker(h.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			// Fresh context so the cancellation doesn't immediately
			// kill the DELETE.
			shutCtx, cancel := context.WithTimeout(context.Background(), h.cfg.ShutdownTimeout)
			if err := h.store.DeleteReplica(shutCtx, h.cfg.ReplicaID, h.cfg.Nonce); err != nil {
				slog.Warn("coord: shutdown DELETE for replica failed", "replica", h.cfg.ReplicaID, "err", err)
			}
			cancel()
			return
		case <-t.C:
			h.beat(ctx)
		}
	}
}

// replicaIDPattern validates LOOMCYCLE_REPLICA_ID values.
// Accepts either a UUID4 or a short alphanumeric label (operator-
// supplied, ≤ 64 chars). The character class is deliberately narrow:
// LISTEN channel names are quoted by pgx so most input would survive,
// but constraining it here means a replica_id can also serve as a
// log-line key, a cluster admin label, and a row PK without escaping
// concerns at any of those sites.
var replicaIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// ValidateReplicaID enforces the format. Called once at config-load.
// Empty replica_id is the "single-replica mode" sentinel and is
// accepted by callers above this layer; the validation here is for
// non-empty values only.
func ValidateReplicaID(id string) error {
	if id == "" {
		return errors.New("replica id is empty")
	}
	if !replicaIDPattern.MatchString(id) {
		return fmt.Errorf("replica id %q: must match [A-Za-z0-9][A-Za-z0-9_-]{0,63}", id)
	}
	return nil
}
