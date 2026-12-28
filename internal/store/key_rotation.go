package store

import "context"

// QueuedSecretsRow is the sealed per-run secrets of one queued run: the
// `secrets` object of runs.queued_input and nothing else of the request, so
// a survey of the keys never loads a prompt.
type QueuedSecretsRow struct {
	RunID    string
	TenantID string
	// Secrets is the JSON text of a credential.Sealed envelope.
	Secrets string
}

// TOTPSealedRow is one user's TOTP secret as stored: the JSON text of a
// credential.Sealed envelope.
type TOTPSealedRow struct {
	TenantID string
	Subject  string
	Sealed   string
}

// PepperHolder is one person who still has Rows hashes keyed by the pepper
// PepperKID names ("" when the row records none).
type PepperHolder struct {
	TenantID  string
	Subject   string
	PepperKID string
	Rows      int64
}

// KeyRotationStore reads, across every tenant, the rows that depend on
// LOOMCYCLE_SECRET_KEY (RFC JE), so an operator can see what still needs the
// previous key. These are deployment-wide reads on purpose and take no
// tenant: only `loomcycle secrets` and the admin-only status route may use
// them. Credentials come from CredentialDefListAll, tokens from
// OperatorTokenStore and the audit chain from AuditStore.
type KeyRotationStore interface {
	// UserTOTPSealedList returns every user's sealed TOTP secret, by tenant
	// and subject.
	UserTOTPSealedList(ctx context.Context) ([]TOTPSealedRow, error)
	// OIDCSigningKeyListAll returns the id_token signing keys of every
	// algorithm, by algorithm then kid.
	OIDCSigningKeyListAll(ctx context.Context) ([]OIDCSigningKeyRow, error)
	// QueuedSecretsList returns the sealed secrets of every run that has
	// some stored, by run id.
	QueuedSecretsList(ctx context.Context) ([]QueuedSecretsRow, error)
	// UserCredentialPepperCounts counts stored passwords by the pepper id
	// they record.
	UserCredentialPepperCounts(ctx context.Context) (map[string]int64, error)
	// UserCredentialPepperHolders is the same broken down by person, sorted
	// by tenant, subject and pepper id.
	UserCredentialPepperHolders(ctx context.Context) ([]PepperHolder, error)
	// UserRecoveryCodePepperCounts counts unused recovery codes by the pepper
	// id in front of the stored hash, "" for a code stored without one.
	UserRecoveryCodePepperCounts(ctx context.Context) (map[string]int64, error)
	// UserRecoveryCodePepperHolders is the same broken down by person.
	UserRecoveryCodePepperHolders(ctx context.Context) ([]PepperHolder, error)
}
