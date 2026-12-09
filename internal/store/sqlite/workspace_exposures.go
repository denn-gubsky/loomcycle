package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC GW exposure queries live in internal/store/sqlshared.

func (s *Store) WorkspaceExposureCreate(ctx context.Context, row store.WorkspaceExposure, max int) (store.WorkspaceExposure, error) {
	return sqlshared.WorkspaceExposureCreateWith(ctx, s.shared(), row, max, func(fn func(sqlshared.Querier) error) error {
		return s.immediateTx(ctx, func(conn *sql.Conn) error { return fn(sqlshared.SQLiteConn(conn)) })
	})
}

func (s *Store) WorkspaceExposureGet(ctx context.Context, tenantID, id string) (store.WorkspaceExposure, error) {
	return sqlshared.WorkspaceExposureGet(ctx, s.shared(), tenantID, id)
}

func (s *Store) WorkspaceExposureListByWorkspace(ctx context.Context, tenantID, workspaceID string) ([]store.WorkspaceExposure, error) {
	return sqlshared.WorkspaceExposureListByWorkspace(ctx, s.shared(), tenantID, workspaceID)
}

func (s *Store) WorkspaceExposureListByUser(ctx context.Context, tenantID, userID string) ([]store.WorkspaceExposure, error) {
	return sqlshared.WorkspaceExposureListByUser(ctx, s.shared(), tenantID, userID)
}

func (s *Store) WorkspaceExposureClose(ctx context.Context, tenantID, id, reason string, at time.Time) (bool, error) {
	return sqlshared.WorkspaceExposureClose(ctx, s.shared(), tenantID, id, reason, at)
}

func (s *Store) WorkspaceExposurePurgeClosed(ctx context.Context, before time.Time) (int64, error) {
	return sqlshared.WorkspaceExposurePurgeClosed(ctx, s.shared(), before)
}

func (s *Store) WorkspaceExposureTouch(ctx context.Context, tenantID, id string, at time.Time) error {
	return sqlshared.WorkspaceExposureTouch(ctx, s.shared(), tenantID, id, at)
}

func (s *Store) WorkspaceExposureListIdle(ctx context.Context, before time.Time) ([]store.WorkspaceExposure, error) {
	return sqlshared.WorkspaceExposureListIdle(ctx, s.shared(), before)
}

func (s *Store) WorkspaceExposureExtendLease(ctx context.Context, tenantID, id string, until time.Time) (time.Time, error) {
	return sqlshared.WorkspaceExposureExtendLease(ctx, s.shared(), tenantID, id, until)
}

func (s *Store) WorkspaceExposureClearLease(ctx context.Context, tenantID, id string) (bool, error) {
	return sqlshared.WorkspaceExposureClearLease(ctx, s.shared(), tenantID, id)
}

func (s *Store) WorkspaceExposureSetTree(ctx context.Context, tenantID, id string, from, to *string) (bool, error) {
	return sqlshared.WorkspaceExposureSetTree(ctx, s.shared(), tenantID, id, from, to)
}

func (s *Store) WorkspaceExposureSetData(ctx context.Context, tenantID, id string, from, to *string) (bool, error) {
	return sqlshared.WorkspaceExposureSetData(ctx, s.shared(), tenantID, id, from, to)
}

func (s *Store) WorkspaceExposureSetDesign(ctx context.Context, tenantID, id string, from, to *string) (bool, error) {
	return sqlshared.WorkspaceExposureSetDesign(ctx, s.shared(), tenantID, id, from, to)
}

func (s *Store) WorkspaceExposureSetFeeds(ctx context.Context, tenantID, id string, from, to *string) (bool, error) {
	return sqlshared.WorkspaceExposureSetFeeds(ctx, s.shared(), tenantID, id, from, to)
}

func (s *Store) WorkspaceExposureSetFeedWrite(ctx context.Context, tenantID, id string, dataFrom, dataTo, feedsFrom, feedsTo *string) (bool, error) {
	return sqlshared.WorkspaceExposureSetFeedWrite(ctx, s.shared(), tenantID, id, dataFrom, dataTo, feedsFrom, feedsTo)
}

func (s *Store) WorkspaceExposureClaimFeeds(ctx context.Context, tenantID, id, holder string, now, until time.Time) (bool, error) {
	return sqlshared.WorkspaceExposureClaimFeeds(ctx, s.shared(), tenantID, id, holder, now, until)
}

func (s *Store) WorkspaceExposureReleaseFeeds(ctx context.Context, tenantID, id, holder string) error {
	return sqlshared.WorkspaceExposureReleaseFeeds(ctx, s.shared(), tenantID, id, holder)
}

func (s *Store) WorkspaceExposureListFed(ctx context.Context) ([]store.WorkspaceExposure, error) {
	return sqlshared.WorkspaceExposureListFed(ctx, s.shared())
}
