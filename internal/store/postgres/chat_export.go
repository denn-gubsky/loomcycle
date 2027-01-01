package postgres

import (
	"context"
	"fmt"
	"strconv"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The reads a chat export makes before chat retention deletes the chat. They are
// complete: the delete takes every row, so a capped list would lose some.

// MemoryPendingOfAgedSession: see the store.Store interface for the contract.
func (s *Store) MemoryPendingOfAgedSession(ctx context.Context, sessionID string) ([]store.MemoryPendingRow, error) {
	return s.readMemoryPending(ctx, nil, sqlshared.Postgres.Rebind(sqlshared.AgedPendingWhere), sessionID, sessionID)
}

// InterruptPageByRun: see the store.Store interface for the contract.
func (s *Store) InterruptPageByRun(ctx context.Context, runID string, after store.InterruptRow, limit int) ([]store.InterruptRow, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("interrupts: page: limit must be positive")
	}
	q := `
		SELECT interrupt_id, run_id, kind, status,
		       question, options::text, context_data, priority,
		       answer, answer_meta::text,
		       created_at, expires_at, resolved_at, resolved_by,
		       user_id, agent_id, agent_name, allow_other, recommended::text, walk_pause
		FROM interrupts
		WHERE run_id = $1`
	args := []any{runID}
	if after.InterruptID != "" {
		q += ` AND (created_at, interrupt_id) > ($2, $3)`
		args = append(args, after.CreatedAt, after.InterruptID)
	}
	q += ` ORDER BY created_at, interrupt_id LIMIT $` + strconv.Itoa(len(args)+1)
	rows, err := s.pool.Query(ctx, q, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("interrupts: page: %w", err)
	}
	defer rows.Close()
	var out []store.InterruptRow
	for rows.Next() {
		r, err := s.scanInterruptRow(rows)
		if err != nil {
			return nil, fmt.Errorf("interrupts: page scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
