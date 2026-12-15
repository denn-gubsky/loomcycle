package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC HM Amendment 5 §A5.1 font_defs and font_files queries live in
// internal/store/sqlshared, written once for both stores.

func (s *Store) FontDefCreate(ctx context.Context, row store.FontDefRow, refs []string, files []store.FontFile, maxTenantBytes int64) (store.FontDefRow, error) {
	return sqlshared.FontDefCreate(ctx, s.shared(), row, refs, files, maxTenantBytes)
}

func (s *Store) FontDefGet(ctx context.Context, tenantID, defID string) (store.FontDefRow, error) {
	return sqlshared.FontDefGet(ctx, s.shared(), tenantID, defID)
}

func (s *Store) FontDefListByName(ctx context.Context, tenantID, name string) ([]store.FontDefRow, error) {
	return sqlshared.FontDefListByName(ctx, s.shared(), tenantID, name)
}

func (s *Store) FontDefListNames(ctx context.Context, tenantID string) ([]store.FontDefNameSummary, error) {
	return sqlshared.FontDefListNames(ctx, s.shared(), tenantID)
}

func (s *Store) FontDefSetActive(ctx context.Context, tenantID, name, defID, promotedBy string) error {
	return sqlshared.FontDefSetActive(ctx, s.shared(), tenantID, name, defID, promotedBy)
}

func (s *Store) FontDefGetActive(ctx context.Context, tenantID, name string) (store.FontDefRow, error) {
	return sqlshared.FontDefGetActive(ctx, s.shared(), tenantID, name)
}

func (s *Store) FontDefSetRetired(ctx context.Context, tenantID, defID string, retired bool) error {
	return sqlshared.FontDefSetRetired(ctx, s.shared(), tenantID, defID, retired)
}

func (s *Store) FontFileGet(ctx context.Context, tenantID, sha256 string) (store.FontFile, error) {
	return sqlshared.FontFileGet(ctx, s.shared(), tenantID, sha256)
}

func (s *Store) FontFileUsage(ctx context.Context, tenantID string) (int64, error) {
	return sqlshared.FontFileUsage(ctx, s.shared(), tenantID)
}
