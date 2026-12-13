package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// RFC ID part C id_token signing keys — the shared-dialect implementation
// (sqlshared/oidc_keys.go).

func (s *Store) OIDCSigningKeyCreate(ctx context.Context, row store.OIDCSigningKeyRow) error {
	return sqlshared.OIDCSigningKeyCreate(ctx, s.shared(), row)
}

func (s *Store) OIDCSigningKeyList(ctx context.Context) ([]store.OIDCSigningKeyRow, error) {
	return sqlshared.OIDCSigningKeyList(ctx, s.shared())
}

func (s *Store) OIDCSigningKeyDelete(ctx context.Context, kid string) error {
	return sqlshared.OIDCSigningKeyDelete(ctx, s.shared(), kid)
}
