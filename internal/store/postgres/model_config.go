package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC IU model configuration queries live in internal/store/sqlshared.

func (s *Store) ModelConfigAppend(ctx context.Context, row store.ModelConfigRow, base int64) (store.ModelConfigRow, error) {
	return sqlshared.ModelConfigAppend(ctx, s.shared(), row, base)
}

func (s *Store) ModelConfigGet(ctx context.Context, scope, tenantID string, revision int64) (store.ModelConfigRow, error) {
	return sqlshared.ModelConfigGet(ctx, s.shared(), scope, tenantID, revision)
}

func (s *Store) ModelConfigCurrent(ctx context.Context) ([]store.ModelConfigRow, error) {
	return sqlshared.ModelConfigCurrent(ctx, s.shared())
}

func (s *Store) ModelConfigRevisions(ctx context.Context, scope, tenantID string) ([]store.ModelConfigRow, error) {
	return sqlshared.ModelConfigRevisions(ctx, s.shared(), scope, tenantID)
}

func (s *Store) ModelConfigPolicyList(ctx context.Context) ([]store.ModelConfigPolicyRow, error) {
	return sqlshared.ModelConfigPolicyList(ctx, s.shared())
}

func (s *Store) ModelConfigPolicyGet(ctx context.Context, tenantID string) (store.ModelConfigPolicyRow, error) {
	return sqlshared.ModelConfigPolicyGet(ctx, s.shared(), tenantID)
}

func (s *Store) ModelConfigPolicyPut(ctx context.Context, row store.ModelConfigPolicyRow) error {
	return sqlshared.ModelConfigPolicyPut(ctx, s.shared(), row)
}

func (s *Store) ModelConfigPolicyDelete(ctx context.Context, tenantID string) (bool, error) {
	return sqlshared.ModelConfigPolicyDelete(ctx, s.shared(), tenantID)
}
