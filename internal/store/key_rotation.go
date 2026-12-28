package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
)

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

// TokenHashRow is one operator token that still authenticates, with the
// stored hash (never the token) and whose it is.
type TokenHashRow struct {
	DefID     string
	TenantID  string
	Subject   string
	TokenHash string
}

// KeyRotationStore reads, across every tenant, the rows that depend on
// LOOMCYCLE_SECRET_KEY (RFC JE), so an operator can see what still needs the
// previous key, and moves the sealed ones. These are deployment-wide on
// purpose and take no tenant: only `loomcycle secrets` and the admin-only
// status route may use them. Credentials come from CredentialDefListAll and
// the audit chain from AuditStore.
type KeyRotationStore interface {
	// UserTOTPSealedList returns every user's sealed TOTP secret, by tenant
	// and subject.
	UserTOTPSealedList(ctx context.Context) ([]TOTPSealedRow, error)
	// OIDCSigningKeyListAll returns the id_token signing keys of every
	// algorithm, by algorithm then kid.
	OIDCSigningKeyListAll(ctx context.Context) ([]OIDCSigningKeyRow, error)
	// OperatorTokenHashList returns every token that authenticates at now
	// (OperatorTokenDefRow.ValidAt), by def id. One query, because a
	// deployment holds a token name per person.
	OperatorTokenHashList(ctx context.Context, now time.Time) ([]TokenHashRow, error)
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

	// The four writes below replace a sealed value with the same secret
	// sealed under another key (`loomcycle secrets reseal`). Each is a
	// compare-and-set on the stored value as it was read: false, and nothing
	// written, when the row changed or is gone, so a server writing the same
	// row at the same time is never overwritten. None touches anything else,
	// updated_at included: that says when a person changed the value.

	// CredentialDefReseal replaces the definition of row, which must be as
	// CredentialDefListAll returned it.
	CredentialDefReseal(ctx context.Context, row credentialdef.Row, definition json.RawMessage) (bool, error)
	// UserTOTPReseal replaces the sealed secret of row.
	UserTOTPReseal(ctx context.Context, row TOTPSealedRow, sealed string) (bool, error)
	// OIDCSigningKeyReseal replaces the sealed private half of row.
	OIDCSigningKeyReseal(ctx context.Context, row OIDCSigningKeyRow, sealed string) (bool, error)
	// QueuedSecretsReseal replaces the secrets inside a queued run's stored
	// request and leaves the request around them.
	QueuedSecretsReseal(ctx context.Context, row QueuedSecretsRow, secrets string) (bool, error)
}
