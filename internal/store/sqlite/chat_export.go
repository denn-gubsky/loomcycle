package sqlite

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The reads a chat export makes before chat retention deletes the chat. They are
// complete: the delete takes every row, so a capped list would lose some.

// MemoryPendingOfAgedSession: see the store.Store interface for the contract.
func (s *Store) MemoryPendingOfAgedSession(ctx context.Context, sessionID string) ([]store.MemoryPendingRow, error) {
	return s.readMemoryPending(ctx, nil, sqlshared.AgedPendingWhere, sessionID, sessionID)
}

// InterruptPageByRun: see the store.Store interface for the contract.
func (s *Store) InterruptPageByRun(ctx context.Context, runID string, after store.InterruptRow, limit int) ([]store.InterruptRow, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("interrupts: page: limit must be positive")
	}
	q := `
		SELECT interrupt_id, run_id, kind, status,
		       question, options, context_data, priority,
		       answer, answer_meta,
		       created_at, expires_at, resolved_at, resolved_by,
		       user_id, agent_id, agent_name, allow_other, recommended, walk_pause
		FROM interrupts
		WHERE run_id = ?`
	args := []any{runID}
	if after.InterruptID != "" {
		q += ` AND (created_at, interrupt_id) > (?, ?)`
		args = append(args, after.CreatedAt.UnixNano(), after.InterruptID)
	}
	q += ` ORDER BY created_at, interrupt_id LIMIT ?`
	rows, err := s.db.QueryContext(ctx, q, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("interrupts: page: %w", err)
	}
	defer rows.Close()
	var out []store.InterruptRow
	for rows.Next() {
		r, err := scanInterruptRow(rows)
		if err != nil {
			return nil, fmt.Errorf("interrupts: page scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
