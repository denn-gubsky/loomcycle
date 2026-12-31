package coord

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RuntimeStateStore is the v0.12.3 Phase 4 read/write surface for
// the cluster's pause state. Backed by the single-row runtime_state
// table (id = 'singleton'). Every replica in cluster mode reads
// here on its run-admission gate + iteration-boundary check (via
// pause.Manager's 1s cache); only pause/resume callers write.
//
// Lives in the coord package alongside ReplicaStore + UserQuotaStore
// — Postgres-only (SQLite refuses cluster mode), takes a pgxpool
// directly (not the store.Store interface).
type RuntimeStateStore struct {
	pool *pgxpool.Pool
}

func NewRuntimeStateStore(pool *pgxpool.Pool) *RuntimeStateStore {
	return &RuntimeStateStore{pool: pool}
}

// Get reads the singleton state row: the state, and when it was written, which
// is the version Swap compares. Returns ("running", zero time, nil) if the row
// doesn't exist (migration 0025 seeds it on first apply, so this should never
// happen in practice; the defensive default keeps the boot path resilient
// against an out-of-band migration rollback).
func (s *RuntimeStateStore) Get(ctx context.Context) (state string, changedAt time.Time, err error) {
	err = s.pool.QueryRow(ctx, `
		SELECT state, state_changed_at
		  FROM runtime_state
		 WHERE id = 'singleton'
	`).Scan(&state, &changedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "running", time.Time{}, nil
		}
		return "", time.Time{}, fmt.Errorf("runtime_state get: %w", err)
	}
	return state, changedAt, nil
}

// Swap writes the singleton row if it is still the version seen (Get's
// changedAt), and returns the new version; swapped is false when another
// replica wrote it since. state must be one of "running", "pausing", "paused";
// validation is the caller's responsibility (the schema has no CHECK constraint
// so we can add states without a migration). paused_at is written when state is
// "paused" and cleared otherwise.
//
// The new version is always later than the one it replaces, whatever the
// database's clock did meanwhile, so no two versions are equal.
func (s *RuntimeStateStore) Swap(ctx context.Context, seen time.Time, state string, pausedRunsCount int) (changedAt time.Time, swapped bool, err error) {
	if state == "" {
		return time.Time{}, false, errors.New("runtime_state: state is empty")
	}
	err = s.pool.QueryRow(ctx, `
		INSERT INTO runtime_state (id, state, state_changed_at, paused_at, paused_runs_count)
		VALUES ('singleton', $1, clock_timestamp(), CASE WHEN $1 = 'paused' THEN now() END, $2)
		ON CONFLICT (id) DO UPDATE
		   SET state             = EXCLUDED.state,
		       state_changed_at  = GREATEST(clock_timestamp(), runtime_state.state_changed_at + interval '1 microsecond'),
		       paused_at         = EXCLUDED.paused_at,
		       paused_runs_count = EXCLUDED.paused_runs_count
		 WHERE runtime_state.state_changed_at = $3
		RETURNING state_changed_at
	`, state, pausedRunsCount, seen).Scan(&changedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("runtime_state set %s: %w", state, err)
	}
	return changedAt, true, nil
}
