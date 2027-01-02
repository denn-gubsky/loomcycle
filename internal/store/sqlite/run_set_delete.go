package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// inJSON is an IN-list bound as ONE parameter (a JSON array of ids). A run
// tree can hold thousands of runs, and one `?` per id would both rebuild the
// statement per call and run into the bound-variable limit.
const inJSON = `(SELECT value FROM json_each(?))`

// DeleteRunSet: see the store.Store interface for the contract.
//
// BEGIN IMMEDIATE, on a pinned connection (the MemoryIncrement pattern: the
// driver has no per-transaction way to ask for it). The checks below decide
// whether to delete, so they must read the rows the delete will remove and no
// writer may get between the two. A deferred transaction would read under a
// shared lock and take the write lock only at the first DELETE; IMMEDIATE
// holds it from the first statement, and SQLite has one writer.
func (s *Store) DeleteRunSet(ctx context.Context, runIDs, sessionIDs []string) (store.RunSetDeletion, error) {
	var out store.RunSetDeletion
	runIDs, sessionIDs = store.DedupIDs(runIDs), store.DedupIDs(sessionIDs)
	if len(runIDs) == 0 && len(sessionIDs) == 0 {
		return out, nil
	}
	runsJSON, err := json.Marshal(runIDs)
	if err != nil {
		return out, err
	}
	runs := string(runsJSON)

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return out, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return out, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	// Every named run's state, and the session it belongs to. The columns are
	// read as nullable so a NULL reaches RunDeletable as "" and is refused,
	// rather than being coalesced into a state that passes.
	candidates := append([]string(nil), sessionIDs...)
	rows, err := conn.QueryContext(ctx,
		`SELECT id, session_id, status, pause_state FROM runs WHERE id IN `+inJSON+` ORDER BY id`, runs)
	if err != nil {
		return out, err
	}
	live := ""
	for rows.Next() {
		var (
			id, sessionID      string
			status, pauseState sql.NullString
		)
		if err := rows.Scan(&id, &sessionID, &status, &pauseState); err != nil {
			rows.Close()
			return out, err
		}
		if live == "" && !store.RunDeletable(status.String, pauseState.String) {
			live = id
		}
		candidates = append(candidates, sessionID)
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if live != "" {
		return out, &store.ErrRunLive{RunID: live}
	}
	// The set must still be a whole tree: a child started under it after the
	// caller walked it would otherwise be left with a parent that is gone.
	var outside sql.NullString
	if err := conn.QueryRowContext(ctx,
		`SELECT MIN(id) FROM runs WHERE parent_run_id IN `+inJSON+` AND id NOT IN `+inJSON,
		runs, runs).Scan(&outside); err != nil {
		return out, err
	}
	if outside.Valid {
		return out, &store.ErrRunLive{RunID: outside.String, Outside: true}
	}

	if err := deleteRunRows(ctx, conn, deleteAll, runs, &out); err != nil {
		return out, err
	}

	// A session goes only when no run of it is left: a continued session
	// holds several runs, and the ones outside this set keep it. Decided here,
	// from the rows as they are after the delete above and under the same
	// write lock, so a continuation cannot add a run in between.
	candsJSON, err := json.Marshal(store.DedupIDs(candidates))
	if err != nil {
		return out, err
	}
	rows, err = conn.QueryContext(ctx,
		`SELECT id FROM sessions WHERE id IN `+inJSON+`
		   AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.session_id = sessions.id)`, string(candsJSON))
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return out, err
		}
		out.RemovedSessionIDs = append(out.RemovedSessionIDs, id)
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	sort.Strings(out.RemovedSessionIDs)
	if len(out.RemovedSessionIDs) > 0 {
		removedJSON, err := json.Marshal(out.RemovedSessionIDs)
		if err != nil {
			return out, err
		}
		if err := deleteSessionRows(ctx, conn, deleteAll, string(removedJSON), &out); err != nil {
			return out, err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return out, err
	}
	committed = true
	return out, nil
}

// DeleteSessionCascade: see the store.Store interface for the contract.
func (s *Store) DeleteSessionCascade(ctx context.Context, sessionID string) error {
	_, err := s.deleteSession(ctx, sessionID, nil)
	return err
}

// DeleteAgedSession: see the store.Store interface for the contract.
func (s *Store) DeleteAgedSession(ctx context.Context, sessionID string, olderThan time.Time) (bool, error) {
	return s.deleteSession(ctx, sessionID, &olderThan)
}

// deleteSession deletes a session with its runs and what is stored about them.
// With agedBefore it is chat retention's delete: only a session still prunable
// at that cutoff goes, and false says it was not.
func (s *Store) deleteSession(ctx context.Context, sessionID string, agedBefore *time.Time) (bool, error) {
	aged := deleteAll
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if agedBefore != nil {
		aged = deleteAged
		var still bool
		args := append(store.TerminalRunStatusArgs(), agedBefore.UnixNano(), sessionID, sessionID)
		// One row always: with no run, or a pinned or missing session, it says no.
		// #nosec G202 -- "?" placeholders only; values are bound
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) > 0
			    AND COALESCE(SUM(CASE WHEN status NOT IN (`+sqlitePlaceholders(len(store.TerminalRunStatuses))+`)
			                            OR pause_state IN ('paused', 'pausing')
			                          THEN 1 ELSE 0 END), 0) = 0
			    AND COALESCE(MAX(completed_at) < ?, 0)
			   FROM runs WHERE session_id = ?
			    AND EXISTS (SELECT 1 FROM sessions WHERE id = ? AND COALESCE(pinned, 0) = 0)`, args...).Scan(&still); err != nil {
			return false, fmt.Errorf("delete aged session: check: %w", err)
		}
		if !still {
			return false, nil
		}
	}
	// json_group_array over no rows is "[]", which deletes nothing.
	var runs, session string
	if err := tx.QueryRowContext(ctx,
		`SELECT (SELECT json_group_array(id) FROM runs WHERE session_id = ?), json_array(?)`,
		sessionID, sessionID).Scan(&runs, &session); err != nil {
		return false, err
	}
	var counts store.RunSetDeletion
	if err := deleteRunRows(ctx, tx, aged, runs, &counts); err != nil {
		return false, err
	}
	if err := deleteSessionRows(ctx, tx, aged, session, &counts); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// deleteStep is one table's delete: the count it adds to and a query taking the
// ids as one JSON array.
type deleteStep struct {
	dst   *int
	query string
	// agedOnly is a condition a row must also meet for chat retention to
	// delete it; "" is none. Only a row an erasure can still find without its
	// run may stay (sqlshared.AgedPendingOfRun).
	agedOnly string
}

// What a session delete is for. It decides which rows about the runs go too.
const (
	deleteAll  = false // an erasure, or a caller's delete: everything
	deleteAged = true  // chat retention: the steps' agedOnly applies
)

// deleteRunRows deletes the named runs (a JSON array of ids) and every row
// stored about them. It is the one list of those tables for every delete
// (DeleteRunSet, DeleteSessionCascade, DeleteAgedSession): a table added here is
// cleared by all of them unless its step says what retention keeps. The usage
// ledger is not on it; it has its own retention.
func deleteRunRows(ctx context.Context, tx execer, aged bool, runs string, out *store.RunSetDeletion) error {
	// Events before runs: they reference the run row. Explicit rather than by
	// FK cascade, so the result does not depend on the foreign_keys pragma.
	return deleteRows(ctx, tx, aged, runs, []deleteStep{
		{dst: &out.Events, query: `DELETE FROM events WHERE run_id IN ` + inJSON},
		{dst: &out.Interrupts, query: `DELETE FROM interrupts WHERE run_id IN ` + inJSON},
		{dst: &out.Evaluations, query: `DELETE FROM evaluations WHERE run_id IN ` + inJSON},
		{dst: &out.MemoryPending, query: `DELETE FROM memory_pending WHERE source_run_id IN ` + inJSON, agedOnly: sqlshared.AgedPendingOfRun},
		{dst: &out.ReviewVerdicts, query: `DELETE FROM run_verdicts WHERE run_id IN ` + inJSON},
		{dst: &out.Runs, query: `DELETE FROM runs WHERE id IN ` + inJSON},
	})
}

// deleteSessionRows deletes the named sessions (a JSON array of ids), whose runs
// are gone already, and every row stored about them. Shared as deleteRunRows is.
func deleteSessionRows(ctx context.Context, tx execer, aged bool, sessions string, out *store.RunSetDeletion) error {
	return deleteRows(ctx, tx, aged, sessions, []deleteStep{
		{dst: &out.MemoryPending, query: `DELETE FROM memory_pending WHERE source_session_id IN ` + inJSON, agedOnly: sqlshared.AgedPendingOfSession},
		{dst: &out.Events, query: `DELETE FROM events WHERE session_id IN ` + inJSON},
		{dst: &out.SessionEmbeddings, query: `DELETE FROM session_embeddings WHERE session_id IN ` + inJSON},
		{dst: &out.Sessions, query: `DELETE FROM sessions WHERE id IN ` + inJSON},
	})
}

func deleteRows(ctx context.Context, tx execer, aged bool, ids string, steps []deleteStep) error {
	for _, d := range steps {
		query := d.query
		if aged {
			query += d.agedOnly
		}
		res, err := tx.ExecContext(ctx, query, ids)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		*d.dst += int(n)
	}
	return nil
}
