package sqlshared

import (
	"context"
	"fmt"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TranscriptRows is both stores' TranscriptRows; the events_by_session
// (session_id, seq) index serves the range and the order.
func TranscriptRows(ctx context.Context, q Querier, sessionID string, sel store.TranscriptQuery) ([]store.Event, error) {
	query, args := `SELECT seq, run_id, ts, type, payload FROM events WHERE session_id = ?`, []any{sessionID}
	if sel.After > 0 {
		query, args = query+` AND seq > ?`, append(args, sel.After)
	}
	if sel.Before > 0 {
		query, args = query+` AND seq < ?`, append(args, sel.Before)
	}
	if len(sel.Types) > 0 {
		query += ` AND type IN (` + Placeholders(len(sel.Types)) + `)`
		for _, t := range sel.Types {
			args = append(args, t)
		}
	}
	if sel.Newest {
		query += ` ORDER BY seq DESC`
	} else {
		query += ` ORDER BY seq ASC`
	}
	if sel.Limit > 0 {
		query, args = query+` LIMIT ?`, append(args, sel.Limit)
	}
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("transcript rows: %w", err)
	}
	defer rows.Close()
	var out []store.Event
	for rows.Next() {
		ev := store.Event{SessionID: sessionID}
		if err := rows.Scan(&ev.Seq, &ev.RunID, q.Dialect().TimeDest(&ev.Timestamp), &ev.Type, &ev.Payload); err != nil {
			return nil, fmt.Errorf("transcript rows: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("transcript rows: %w", err)
	}
	if sel.Newest {
		slices.Reverse(out)
	}
	return out, nil
}
