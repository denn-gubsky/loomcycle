package sqlshared

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC JR: walk groups (store.WalkGroupStore). The functions ending in Tx run
// inside a transaction the backend opened holding the group's lock: BEGIN
// IMMEDIATE in SQLite, an advisory lock in Postgres.

const (
	walkPlaceRuns = ` FROM walk_places p JOIN runs r ON r.id = p.run_id`
	// walkPlaceLive is a place that counts: its run has not ended.
	walkPlaceLive = `r.status IN ('running', 'queued')`

	walkGroupUseSelect = `SELECT g.tenant_id, g.name, g.max_running, g.updated_at, g.updated_by,
		(SELECT COUNT(*)` + walkPlaceRuns + ` WHERE p.tenant_id = g.tenant_id AND p.group_name = g.name AND r.status = 'running'),
		(SELECT COUNT(*)` + walkPlaceRuns + ` WHERE p.tenant_id = g.tenant_id AND p.group_name = g.name AND r.status = 'queued')
		FROM walk_groups g`

	walkPlaceSelect = `SELECT p.run_id, p.tenant_id, p.group_name, p.chunk_scope, p.chunk_id, p.waited`
)

func scanWalkGroupUse(d Dialect, r Row) (store.WalkGroupUse, error) {
	var g store.WalkGroupUse
	err := r.Scan(&g.TenantID, &g.Name, &g.MaxRunning, d.TimeDest(&g.UpdatedAt), &g.UpdatedBy, &g.Running, &g.Queued)
	return g, err
}

func scanWalkPlace(r Row) (store.WalkPlace, error) {
	var p store.WalkPlace
	err := r.Scan(&p.RunID, &p.TenantID, &p.Group, &p.ChunkScope, &p.ChunkID, &p.Waited)
	return p, err
}

// WalkGroupPut implements store.WalkGroupStore.
func WalkGroupPut(ctx context.Context, q Querier, row store.WalkGroupRow) error {
	if err := row.Validate(); err != nil {
		return err
	}
	if row.UpdatedAt.IsZero() {
		row.UpdatedAt = time.Now()
	}
	if _, err := q.Exec(ctx, `INSERT INTO walk_groups (tenant_id, name, max_running, updated_at, updated_by)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (tenant_id, name) DO UPDATE SET max_running = excluded.max_running,
			updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
		row.TenantID, row.Name, row.MaxRunning, q.Dialect().TimeArg(row.UpdatedAt), row.UpdatedBy); err != nil {
		return fmt.Errorf("put walk group: %w", err)
	}
	return nil
}

// SnapshotRestoreWalkGroup implements store.WalkGroupStore.
func SnapshotRestoreWalkGroup(ctx context.Context, q Querier, row store.WalkGroupRow) (bool, error) {
	if err := row.Validate(); err != nil {
		return false, err
	}
	n, err := q.Exec(ctx, `INSERT INTO walk_groups (tenant_id, name, max_running, updated_at, updated_by)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (tenant_id, name) DO NOTHING`,
		row.TenantID, row.Name, row.MaxRunning, q.Dialect().TimeArg(row.UpdatedAt), row.UpdatedBy)
	if err != nil {
		return false, fmt.Errorf("restore walk group: %w", err)
	}
	return n > 0, nil
}

// WalkGroupGet implements store.WalkGroupStore.
func WalkGroupGet(ctx context.Context, q Querier, tenantID, name string) (store.WalkGroupUse, error) {
	g, err := scanWalkGroupUse(q.Dialect(), q.QueryRow(ctx, walkGroupUseSelect+` WHERE g.tenant_id = ? AND g.name = ?`, tenantID, name))
	if IsNoRows(err) {
		return store.WalkGroupUse{}, &store.ErrNotFound{Kind: "walk_group", ID: name}
	}
	if err != nil {
		return store.WalkGroupUse{}, fmt.Errorf("get walk group: %w", err)
	}
	return g, nil
}

// WalkGroupList implements store.WalkGroupStore.
func WalkGroupList(ctx context.Context, q Querier, tenantID string, allTenants bool) ([]store.WalkGroupUse, error) {
	query, args := walkGroupUseSelect, []any(nil)
	if !allTenants {
		query, args = query+` WHERE g.tenant_id = ?`, []any{tenantID}
	}
	rows, err := q.Query(ctx, query+` ORDER BY g.tenant_id, g.name`, args...)
	if err != nil {
		return nil, fmt.Errorf("list walk groups: %w", err)
	}
	defer rows.Close()
	out := []store.WalkGroupUse{}
	for rows.Next() {
		g, err := scanWalkGroupUse(q.Dialect(), rows)
		if err != nil {
			return nil, fmt.Errorf("list walk groups: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// WalkGroupDeleteTx implements store.WalkGroupStore's WalkGroupDelete.
func WalkGroupDeleteTx(ctx context.Context, tx Querier, tenantID, name string) error {
	g, err := WalkGroupGet(ctx, tx, tenantID, name)
	if err != nil {
		return err
	}
	if g.Running+g.Queued > 0 {
		return store.ErrWalkGroupInUse
	}
	if _, err := tx.Exec(ctx, `DELETE FROM walk_groups WHERE tenant_id = ? AND name = ?`, tenantID, name); err != nil {
		return fmt.Errorf("delete walk group: %w", err)
	}
	return nil
}

// WalkPlaceDecideTx decides a request: the status the walk's row is created
// with and where it waits, or the walk already on its chunk. The place itself
// is written by WalkPlaceInsertTx once the row exists.
func WalkPlaceDecideTx(ctx context.Context, tx Querier, tenantID, userID string, req store.WalkPlaceRequest) (status store.RunStatus, position int, holder string, err error) {
	g, err := WalkGroupGet(ctx, tx, tenantID, req.Group)
	if err != nil {
		return "", 0, "", err
	}
	if req.ChunkID != "" {
		if holder, err = walkOnChunk(ctx, tx, tenantID, userID, req); err != nil || holder != "" {
			return "", 0, holder, err
		}
	}
	switch {
	case req.StartNow, g.Running < g.MaxRunning && g.Queued == 0:
		return store.RunRunning, 0, "", nil
	case req.Reject:
		return "", 0, "", store.ErrWalkLimit
	case g.Queued >= req.MaxQueued:
		return "", 0, "", &store.WalkQueueFullError{Capacity: req.MaxQueued, Queued: g.Queued}
	}
	return store.RunQueued, g.Queued + 1, "", nil
}

// walkOnChunk is the run id of the group's walk on the requested chunk, "" for
// none or when the new walk is started from inside it.
func walkOnChunk(ctx context.Context, tx Querier, tenantID, userID string, req store.WalkPlaceRequest) (string, error) {
	rows, err := tx.Query(ctx, `SELECT p.run_id`+walkPlaceRuns+`
		WHERE p.tenant_id = ? AND p.group_name = ? AND p.chunk_scope = ? AND p.chunk_id = ?
			AND (p.chunk_scope = 'tenant' OR COALESCE(r.user_id, '') = ?) AND `+walkPlaceLive+`
		ORDER BY p.seq`, tenantID, req.Group, req.ChunkScope, req.ChunkID, userID)
	if err != nil {
		return "", fmt.Errorf("walk on chunk: %w", err)
	}
	defer rows.Close()
	holder := ""
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", fmt.Errorf("walk on chunk: %w", err)
		}
		if slices.Contains(req.Ancestors, id) {
			return "", nil
		}
		if holder == "" {
			holder = id
		}
	}
	return holder, rows.Err()
}

// WalkPlaceInsertTx writes a place, last in its group, and what a queued walk
// is started from.
func WalkPlaceInsertTx(ctx context.Context, tx Querier, p store.WalkPlace, input json.RawMessage) error {
	if _, err := tx.Exec(ctx, `INSERT INTO walk_places (run_id, tenant_id, group_name, chunk_scope, chunk_id, waited)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (run_id) DO NOTHING`,
		p.RunID, p.TenantID, p.Group, p.ChunkScope, p.ChunkID, p.Waited); err != nil {
		return fmt.Errorf("write walk place: %w", err)
	}
	if len(input) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET queued_input = `+tx.Dialect().JSONArg()+` WHERE id = ? AND status = 'queued'`,
		string(input), p.RunID); err != nil {
		return fmt.Errorf("write walk request: %w", err)
	}
	return nil
}

// WalkPlaceMayStartTx is nil when runID is the first waiting walk of its group
// and the group has room.
func WalkPlaceMayStartTx(ctx context.Context, tx Querier, p store.WalkPlace) error {
	g, err := WalkGroupGet(ctx, tx, p.TenantID, p.Group)
	if err != nil {
		return err
	}
	pos, err := WalkQueuePositions(ctx, tx, []string{p.RunID})
	if err != nil {
		return err
	}
	switch {
	case pos[p.RunID] == 0:
		return store.ErrRunNotQueued
	case pos[p.RunID] > 1 || g.Running >= g.MaxRunning:
		return store.ErrWalkLimit
	}
	return nil
}

// WalkQueueHeads implements store.WalkGroupStore. It first deletes the places
// of runs that ended or are gone: a place is written in its run's own
// transaction, so one without a run is never one still being written.
func WalkQueueHeads(ctx context.Context, q Querier) ([]store.WalkPlace, error) {
	if _, err := q.Exec(ctx, `DELETE FROM walk_places WHERE NOT EXISTS
		(SELECT 1 FROM runs r WHERE r.id = walk_places.run_id AND `+walkPlaceLive+`)`); err != nil {
		return nil, fmt.Errorf("prune walk places: %w", err)
	}
	rows, err := q.Query(ctx, walkPlaceSelect+walkPlaceRuns+`
		JOIN walk_groups g ON g.tenant_id = p.tenant_id AND g.name = p.group_name
		WHERE r.status = 'queued'
			AND NOT EXISTS (SELECT 1 FROM walk_places p2 JOIN runs r2 ON r2.id = p2.run_id
				WHERE p2.tenant_id = p.tenant_id AND p2.group_name = p.group_name AND p2.seq < p.seq AND r2.status = 'queued')
			AND (SELECT COUNT(*) FROM walk_places p3 JOIN runs r3 ON r3.id = p3.run_id
				WHERE p3.tenant_id = p.tenant_id AND p3.group_name = p.group_name AND r3.status = 'running') < g.max_running
		ORDER BY p.seq`)
	if err != nil {
		return nil, fmt.Errorf("walk queue heads: %w", err)
	}
	defer rows.Close()
	var out []store.WalkPlace
	for rows.Next() {
		p, err := scanWalkPlace(rows)
		if err != nil {
			return nil, fmt.Errorf("walk queue heads: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// WalkPlaceGet implements store.WalkGroupStore.
func WalkPlaceGet(ctx context.Context, q Querier, runID string) (store.WalkPlace, bool, error) {
	p, err := scanWalkPlace(q.QueryRow(ctx, walkPlaceSelect+` FROM walk_places p WHERE p.run_id = ?`, runID))
	if IsNoRows(err) {
		return store.WalkPlace{}, false, nil
	}
	if err != nil {
		return store.WalkPlace{}, false, fmt.Errorf("get walk place: %w", err)
	}
	return p, true, nil
}

// WalkQueuePositions implements store.WalkGroupStore.
func WalkQueuePositions(ctx context.Context, q Querier, runIDs []string) (map[string]int, error) {
	out := map[string]int{}
	if len(runIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(runIDs))
	for i, id := range runIDs {
		args[i] = id
	}
	rows, err := q.Query(ctx, `SELECT p.run_id, (SELECT COUNT(*) FROM walk_places p2 JOIN runs r2 ON r2.id = p2.run_id
			WHERE p2.tenant_id = p.tenant_id AND p2.group_name = p.group_name AND p2.seq <= p.seq AND r2.status = 'queued')`+walkPlaceRuns+`
		WHERE r.status = 'queued' AND p.run_id IN (?`+strings.Repeat(", ?", len(args)-1)+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("walk queue positions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("walk queue positions: %w", err)
		}
		out[id] = n
	}
	return out, rows.Err()
}
