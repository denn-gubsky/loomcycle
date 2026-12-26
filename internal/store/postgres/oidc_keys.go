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

func (s *Store) OIDCSigningKeyList(ctx context.Context, alg string) ([]store.OIDCSigningKeyRow, error) {
	return sqlshared.OIDCSigningKeyList(ctx, s.shared(), alg)
}

func (s *Store) OIDCSigningKeyDelete(ctx context.Context, alg, kid string) error {
	return sqlshared.OIDCSigningKeyDelete(ctx, s.shared(), alg, kid)
}
