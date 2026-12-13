package postgres

import (
	"context"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// RFC ID part C confidential-client secrets — the shared-dialect
// implementation (sqlshared/client_secrets.go).

func (s *Store) ClientSecretRotate(ctx context.Context, row store.ClientSecretRow, oldExpiresAt time.Time) error {
	return sqlshared.ClientSecretRotate(ctx, s.shared(), row, oldExpiresAt)
}

func (s *Store) ClientSecretsLive(ctx context.Context, clientID string, now time.Time) ([]store.ClientSecretRow, error) {
	return sqlshared.ClientSecretsLive(ctx, s.shared(), clientID, now)
}

func (s *Store) ClientSecretsExpire(ctx context.Context, clientID string, at time.Time) (int64, error) {
	return sqlshared.ClientSecretsExpire(ctx, s.shared(), clientID, at)
}
