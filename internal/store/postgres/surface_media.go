package postgres

import (
	"context"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC IR surface media queries live in internal/store/sqlshared, written
// once for both stores.

func (s *Store) SurfaceMediaPut(ctx context.Context, m store.SurfaceMedia, maxTenantBytes int64) (store.SurfaceMedia, error) {
	return sqlshared.SurfaceMediaPut(ctx, s.shared(), m, maxTenantBytes)
}

func (s *Store) SurfaceMediaGet(ctx context.Context, tenantID, sha256 string) (store.SurfaceMedia, error) {
	return sqlshared.SurfaceMediaGet(ctx, s.shared(), tenantID, sha256)
}

func (s *Store) SurfaceMediaMissing(ctx context.Context, tenantID string, shas []string) ([]string, error) {
	return sqlshared.SurfaceMediaMissing(ctx, s.shared(), tenantID, shas)
}

func (s *Store) SurfaceMediaUsage(ctx context.Context, tenantID string) (int64, error) {
	return sqlshared.SurfaceMediaUsage(ctx, s.shared(), tenantID)
}

func (s *Store) SurfaceMediaSetRefs(ctx context.Context, tenantID, exposureID string, shas []string) error {
	return sqlshared.SurfaceMediaSetRefs(ctx, s.shared(), tenantID, exposureID, shas)
}

func (s *Store) WorkspaceExposureSetTreeMedia(ctx context.Context, tenantID, id string, from, to *string, shas []string) (bool, error) {
	return sqlshared.WorkspaceExposureSetTreeMedia(ctx, s.shared(), tenantID, id, from, to, shas)
}

func (s *Store) SurfaceMediaOfSubject(ctx context.Context, tenantID, subject string) ([]string, []string, error) {
	return sqlshared.SurfaceMediaOfSubject(ctx, s.shared(), tenantID, subject)
}

func (s *Store) SurfaceMediaDropRefs(ctx context.Context, tenantID, exposureID string) error {
	return sqlshared.SurfaceMediaDropRefs(ctx, s.shared(), tenantID, exposureID)
}

func (s *Store) SurfaceMediaCollect(ctx context.Context, olderThan time.Time, limit int) (int, int64, error) {
	return sqlshared.SurfaceMediaCollect(ctx, s.shared(), olderThan, limit)
}

func (s *Store) SurfaceMediaRelease(ctx context.Context, tenantID string, shas []string) (int, int64, error) {
	return sqlshared.SurfaceMediaRelease(ctx, s.shared(), tenantID, shas)
}

func (s *Store) SurfaceMediaStat(ctx context.Context, tenantID, sha256 string) (store.SurfaceMedia, error) {
	return sqlshared.SurfaceMediaStat(ctx, s.shared(), tenantID, sha256)
}

func (s *Store) SurfaceMediaPart(ctx context.Context, tenantID, sha256 string, idx int) ([]byte, error) {
	return sqlshared.SurfaceMediaPart(ctx, s.shared(), tenantID, sha256, idx)
}

func (s *Store) SurfaceMediaStageOpen(ctx context.Context, tenantID string, size, maxTenantBytes int64) (string, error) {
	return sqlshared.SurfaceMediaStageOpen(ctx, s.shared(), tenantID, size, maxTenantBytes)
}

func (s *Store) SurfaceMediaStagePut(ctx context.Context, tenantID, id string, idx int, data []byte) error {
	return sqlshared.SurfaceMediaStagePut(ctx, s.shared(), tenantID, id, idx, data)
}

func (s *Store) SurfaceMediaStagePart(ctx context.Context, tenantID, id string, idx int) ([]byte, error) {
	return sqlshared.SurfaceMediaStagePart(ctx, s.shared(), tenantID, id, idx)
}

func (s *Store) SurfaceMediaStageCommit(ctx context.Context, id string, m store.SurfaceMedia) (store.SurfaceMedia, error) {
	return sqlshared.SurfaceMediaStageCommit(ctx, s.shared(), id, m)
}

func (s *Store) SurfaceMediaStageDrop(ctx context.Context, tenantID, id string) error {
	return sqlshared.SurfaceMediaStageDrop(ctx, s.shared(), tenantID, id)
}

func (s *Store) SurfaceMediaStageCollect(ctx context.Context, olderThan time.Time, limit int) (int, int64, error) {
	return sqlshared.SurfaceMediaStageCollect(ctx, s.shared(), olderThan, limit)
}
