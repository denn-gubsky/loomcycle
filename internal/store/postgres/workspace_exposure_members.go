package postgres

import (
	"context"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC IH member queries live in internal/store/sqlshared.

func (s *Store) memberTx(ctx context.Context) func(func(sqlshared.Querier) error) error {
	return func(fn func(sqlshared.Querier) error) error { return s.shared().InTx(ctx, fn) }
}

func (s *Store) WorkspaceExposureMemberList(ctx context.Context, tenantID, exposureID string) ([]store.WorkspaceExposureMember, error) {
	return sqlshared.WorkspaceExposureMemberList(ctx, s.shared(), tenantID, exposureID)
}

// WorkspaceExposureMemberPut counts after its writes, in the transaction:
// two puts racing on one surface under read-committed may each see only
// its own rows and both pass max. The bound is a resource limit, and one
// over it for a moment is harmless, as an exposure's own count is.
func (s *Store) WorkspaceExposureMemberPut(ctx context.Context, tenantID, exposureID string, rows []store.WorkspaceExposureMember, replace bool, max int) error {
	return sqlshared.WorkspaceExposureMemberPutWith(ctx, tenantID, exposureID, rows, replace, max, s.memberTx(ctx))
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
