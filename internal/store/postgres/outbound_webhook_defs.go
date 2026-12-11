package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC HX §3.3 outbound_webhook_defs queries live in internal/store/sqlshared,
// written once for both stores.

func (s *Store) OutboundWebhookDefCreate(ctx context.Context, row store.OutboundWebhookDefRow) (store.OutboundWebhookDefRow, error) {
	return sqlshared.OutboundWebhookDefCreate(ctx, s.shared(), row)
}

func (s *Store) OutboundWebhookDefGet(ctx context.Context, tenantID, defID string) (store.OutboundWebhookDefRow, error) {
	return sqlshared.OutboundWebhookDefGet(ctx, s.shared(), tenantID, defID)
}

func (s *Store) OutboundWebhookDefListByName(ctx context.Context, key store.OutboundWebhookKey) ([]store.OutboundWebhookDefRow, error) {
	return sqlshared.OutboundWebhookDefListByName(ctx, s.shared(), key)
}

func (s *Store) OutboundWebhookDefListNames(ctx context.Context, tenantID, scope, scopeID string) ([]store.OutboundWebhookDefNameSummary, error) {
	return sqlshared.OutboundWebhookDefListNames(ctx, s.shared(), tenantID, scope, scopeID)
}

func (s *Store) OutboundWebhookDefSetActive(ctx context.Context, key store.OutboundWebhookKey, defID, promotedBy string) error {
	return sqlshared.OutboundWebhookDefSetActive(ctx, s.shared(), key, defID, promotedBy)
}

func (s *Store) OutboundWebhookDefGetActive(ctx context.Context, key store.OutboundWebhookKey) (store.OutboundWebhookDefRow, error) {
	return sqlshared.OutboundWebhookDefGetActive(ctx, s.shared(), key)
}

func (s *Store) OutboundWebhookDefListActive(ctx context.Context, tenantID, scope, scopeID string) ([]store.OutboundWebhookDefRow, error) {
	return sqlshared.OutboundWebhookDefListActive(ctx, s.shared(), tenantID, scope, scopeID)
}

func (s *Store) OutboundWebhookDefSetRetired(ctx context.Context, tenantID, defID string, retired bool) error {
	return sqlshared.OutboundWebhookDefSetRetired(ctx, s.shared(), tenantID, defID, retired)
}

func (s *Store) OutboundWebhookDefDelete(ctx context.Context, tenantID, defID string) (bool, error) {
	return sqlshared.OutboundWebhookDefDelete(ctx, s.shared(), tenantID, defID)
}

func (s *Store) OutboundWebhookDefResolve(ctx context.Context, tenantID, userID, name string) (store.OutboundWebhookDefRow, error) {
	return sqlshared.OutboundWebhookDefResolve(ctx, s.shared(), tenantID, userID, name)
}

func (s *Store) SnapshotReadOutboundWebhookDefs(ctx context.Context) ([]store.OutboundWebhookDefRow, error) {
	return sqlshared.SnapshotReadOutboundWebhookDefs(ctx, s.shared())
}

func (s *Store) SnapshotReadOutboundWebhookDefActive(ctx context.Context) ([]store.OutboundWebhookDefActiveEntry, error) {
	return sqlshared.SnapshotReadOutboundWebhookDefActive(ctx, s.shared())
}

func (s *Store) SnapshotRestoreOutboundWebhookDef(ctx context.Context, row store.OutboundWebhookDefRow) (bool, error) {
	return sqlshared.SnapshotRestoreOutboundWebhookDef(ctx, s.shared(), row)
}

func (s *Store) SnapshotRestoreOutboundWebhookDefActive(ctx context.Context, entry store.OutboundWebhookDefActiveEntry) (bool, error) {
	return sqlshared.SnapshotRestoreOutboundWebhookDefActive(ctx, s.shared(), entry)
}
