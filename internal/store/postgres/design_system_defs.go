package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC HM Amendment 4 §A4.9 design_system_defs queries live in
// internal/store/sqlshared, written once for both stores.

func (s *Store) DesignSystemDefCreate(ctx context.Context, row store.DesignSystemDefRow) (store.DesignSystemDefRow, error) {
	return sqlshared.DesignSystemDefCreate(ctx, s.shared(), row)
}

func (s *Store) DesignSystemDefGet(ctx context.Context, tenantID, defID string) (store.DesignSystemDefRow, error) {
	return sqlshared.DesignSystemDefGet(ctx, s.shared(), tenantID, defID)
}

func (s *Store) DesignSystemDefListByName(ctx context.Context, tenantID, name string) ([]store.DesignSystemDefRow, error) {
	return sqlshared.DesignSystemDefListByName(ctx, s.shared(), tenantID, name)
}

func (s *Store) DesignSystemDefListNames(ctx context.Context, tenantID string) ([]store.DesignSystemDefNameSummary, error) {
	return sqlshared.DesignSystemDefListNames(ctx, s.shared(), tenantID)
}

func (s *Store) DesignSystemDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string) error {
	return sqlshared.DesignSystemDefSetActive(ctx, s.shared(), tenantID, name, defID, promotedByAgentID)
}

func (s *Store) DesignSystemDefGetActive(ctx context.Context, tenantID, name string) (store.DesignSystemDefRow, error) {
	return sqlshared.DesignSystemDefGetActive(ctx, s.shared(), tenantID, name)
}

func (s *Store) DesignSystemDefListActive(ctx context.Context, tenantID string) ([]store.DesignSystemDefRow, error) {
	return sqlshared.DesignSystemDefListActive(ctx, s.shared(), tenantID)
}

func (s *Store) DesignSystemDefSetRetired(ctx context.Context, tenantID, defID string, retired bool) error {
	return sqlshared.DesignSystemDefSetRetired(ctx, s.shared(), tenantID, defID, retired)
}

func (s *Store) SnapshotReadDesignSystemDefs(ctx context.Context) ([]store.DesignSystemDefRow, error) {
	return sqlshared.SnapshotReadDesignSystemDefs(ctx, s.shared())
}

func (s *Store) SnapshotReadDesignSystemDefActive(ctx context.Context) ([]store.DesignSystemDefActiveEntry, error) {
	return sqlshared.SnapshotReadDesignSystemDefActive(ctx, s.shared())
}

func (s *Store) SnapshotRestoreDesignSystemDef(ctx context.Context, row store.DesignSystemDefRow) (bool, error) {
	return sqlshared.SnapshotRestoreDesignSystemDef(ctx, s.shared(), row)
}

func (s *Store) SnapshotRestoreDesignSystemDefActive(ctx context.Context, entry store.DesignSystemDefActiveEntry) (bool, error) {
	return sqlshared.SnapshotRestoreDesignSystemDefActive(ctx, s.shared(), entry)
}
