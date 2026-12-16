package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC IH member queries live in internal/store/sqlshared. A write that
// reads first runs under BEGIN IMMEDIATE (immediateTx), as an exposure's
// create does: a deferred transaction's read snapshot cannot become a write
// once another write commits.

func (s *Store) memberTx(ctx context.Context) func(func(sqlshared.Querier) error) error {
	return func(fn func(sqlshared.Querier) error) error {
		return s.immediateTx(ctx, func(conn *sql.Conn) error { return fn(sqlshared.SQLiteConn(conn)) })
	}
}

func (s *Store) WorkspaceExposureMemberList(ctx context.Context, tenantID, exposureID string) ([]store.WorkspaceExposureMember, error) {
	return sqlshared.WorkspaceExposureMemberList(ctx, s.shared(), tenantID, exposureID)
}

func (s *Store) WorkspaceExposureMemberPut(ctx context.Context, tenantID, exposureID string, rows []store.WorkspaceExposureMember, replace bool, max int, withFeeds bool) error {
	return sqlshared.WorkspaceExposureMemberPutWith(ctx, tenantID, exposureID, rows, replace, max, withFeeds, s.memberTx(ctx))
}

func (s *Store) WorkspaceExposureMemberDelete(ctx context.Context, tenantID, exposureID string, keys []store.WorkspaceExposureMemberKey) ([]store.WorkspaceExposureMember, error) {
	return sqlshared.WorkspaceExposureMemberDeleteWith(ctx, tenantID, exposureID, keys, s.memberTx(ctx))
}

func (s *Store) WorkspaceExposureMembershipsOf(ctx context.Context, tenantID, subject string, groups []string) ([]store.WorkspaceExposureMember, error) {
	return sqlshared.WorkspaceExposureMembershipsOf(ctx, s.shared(), tenantID, subject, groups)
}

func (s *Store) WorkspaceExposureMemberPurgeExpired(ctx context.Context, at time.Time) ([]store.WorkspaceExposureMember, error) {
	return sqlshared.WorkspaceExposureMemberPurgeExpiredWith(ctx, at, s.memberTx(ctx))
}

func (s *Store) WorkspaceExposureExtendViewerLease(ctx context.Context, tenantID, id string, until time.Time) (time.Time, error) {
	return sqlshared.WorkspaceExposureExtendViewerLease(ctx, s.shared(), tenantID, id, until)
}
