package postgres

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

const sessionActivityJob = "sessions_last_activity"

// sessionActivityJobs fill sessions.last_activity_at (migration 0207) for the
// chats older than the column, and build the indexes that list by it.
var sessionActivityJobs = []onlineJob{
	{name: sessionActivityJob, run: fillSessionActivity},
	{name: "sessions_by_user_activity", index: "sessions_by_user_activity", table: "sessions",
		create: `CREATE INDEX CONCURRENTLY sessions_by_user_activity ON sessions (tenant_id, user_id, pinned DESC, last_activity_at DESC, id DESC)`},
	{name: "sessions_by_tenant_activity", index: "sessions_by_tenant_activity", table: "sessions",
		create: `CREATE INDEX CONCURRENTLY sessions_by_tenant_activity ON sessions (tenant_id, pinned DESC, last_activity_at DESC, id DESC)`},
	{name: "sessions_by_activity", index: "sessions_by_activity", table: "sessions",
		create: `CREATE INDEX CONCURRENTLY sessions_by_activity ON sessions (pinned DESC, last_activity_at DESC, id DESC)`},
}

const sessionActivityBatch = 1000

// fillSessionActivity walks the chats by id. The second IS NULL is checked again
// after a wait for the row, so a run that ends meanwhile keeps its newer time.
func fillSessionActivity(ctx context.Context, conn *pgx.Conn) error {
	after := ""
	for {
		var last *string
		err := conn.QueryRow(ctx, `
			WITH batch AS (
				SELECT id FROM sessions WHERE id > $1 AND last_activity_at IS NULL ORDER BY id LIMIT $2
			), filled AS (
				UPDATE sessions s
				   SET last_activity_at = COALESCE((SELECT MAX(GREATEST(r.started_at, r.completed_at)) FROM runs r WHERE r.session_id = s.id), s.created_at)
				  FROM batch WHERE s.id = batch.id AND s.last_activity_at IS NULL
			)
			SELECT MAX(id) FROM batch`, after, sessionActivityBatch).Scan(&last)
		if err != nil {
			return err
		}
		if last == nil {
			return nil
		}
		after = *last
	}
}

// storedActivity remembers that the column is filled, which stays true.
type storedActivity struct {
	ready     atomic.Bool
	nextCheck atomic.Int64 // unix nanoseconds
}

const storedActivityRecheck = 10 * time.Second

// sessionActivityExpr is the SQL for a chat's last activity: the column, or the
// same value worked out for each chat until the column is filled.
func (s *Store) sessionActivityExpr(ctx context.Context) string {
	const column = "s.last_activity_at"
	if s.activity.ready.Load() {
		return column
	}
	now, next := time.Now().UnixNano(), s.activity.nextCheck.Load()
	if now >= next && s.activity.nextCheck.CompareAndSwap(next, now+int64(storedActivityRecheck)) {
		done, err := onlineJob{name: sessionActivityJob}.done(ctx, s.pool)
		if err == nil && done {
			s.activity.ready.Store(true)
			return column
		}
	}
	return "COALESCE(s.last_activity_at, (SELECT MAX(GREATEST(ra.started_at, ra.completed_at)) FROM runs ra WHERE ra.session_id = s.id), s.created_at)"
}

// SubjectSessionIDs implements store.Store.
func (s *Store) SubjectSessionIDs(ctx context.Context, tenantID, userID, after string, limit int) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM sessions WHERE tenant_id = $1 AND user_id = $2 AND id > $3 ORDER BY id LIMIT $4`, tenantID, userID, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list a subject's sessions: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
