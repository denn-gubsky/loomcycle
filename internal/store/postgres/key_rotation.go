package postgres

import (
	"context"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// RFC JE: the deployment-wide reads of what depends on LOOMCYCLE_SECRET_KEY,
// the shared-dialect implementation (sqlshared/key_rotation.go).

func (s *Store) UserTOTPSealedList(ctx context.Context) ([]store.TOTPSealedRow, error) {
	return sqlshared.UserTOTPSealedList(ctx, s.shared())
}

func (s *Store) OIDCSigningKeyListAll(ctx context.Context) ([]store.OIDCSigningKeyRow, error) {
	return sqlshared.OIDCSigningKeyListAll(ctx, s.shared())
}

func (s *Store) OperatorTokenHashList(ctx context.Context, now time.Time) ([]store.TokenHashRow, error) {
	return sqlshared.OperatorTokenHashList(ctx, s.shared(), now)
}

func (s *Store) QueuedSecretsList(ctx context.Context) ([]store.QueuedSecretsRow, error) {
	return sqlshared.QueuedSecretsList(ctx, s.shared())
}

func (s *Store) UserCredentialPepperCounts(ctx context.Context) (map[string]int64, error) {
	return sqlshared.UserCredentialPepperCounts(ctx, s.shared())
}

func (s *Store) UserCredentialPepperHolders(ctx context.Context) ([]store.PepperHolder, error) {
	return sqlshared.UserCredentialPepperHolders(ctx, s.shared())
}

func (s *Store) UserRecoveryCodePepperCounts(ctx context.Context) (map[string]int64, error) {
	return sqlshared.UserRecoveryCodePepperCounts(ctx, s.shared())
}

func (s *Store) UserRecoveryCodePepperHolders(ctx context.Context) ([]store.PepperHolder, error) {
	return sqlshared.UserRecoveryCodePepperHolders(ctx, s.shared())
}
