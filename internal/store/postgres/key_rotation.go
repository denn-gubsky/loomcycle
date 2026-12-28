package postgres

import (
	"context"
	"encoding/json"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// RFC JE: the deployment-wide reads and reseals of what depends on
// LOOMCYCLE_SECRET_KEY, the shared-dialect implementation (sqlshared/key_rotation.go).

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

func (s *Store) CredentialDefReseal(ctx context.Context, row credentialdef.Row, definition json.RawMessage) (bool, error) {
	return sqlshared.CredentialDefReseal(ctx, s.shared(), row, definition)
}

func (s *Store) UserTOTPReseal(ctx context.Context, row store.TOTPSealedRow, sealed string) (bool, error) {
	return sqlshared.UserTOTPReseal(ctx, s.shared(), row, sealed)
}

func (s *Store) OIDCSigningKeyReseal(ctx context.Context, row store.OIDCSigningKeyRow, sealed string) (bool, error) {
	return sqlshared.OIDCSigningKeyReseal(ctx, s.shared(), row, sealed)
}

func (s *Store) QueuedSecretsReseal(ctx context.Context, row store.QueuedSecretsRow, secrets string) (bool, error) {
	return sqlshared.QueuedSecretsReseal(ctx, s.shared(), row, secrets)
}
