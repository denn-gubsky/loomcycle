package sqlshared

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC JE: the deployment-wide reads and the reseals behind `loomcycle
// secrets`. Sealed values are read and written sealed; nothing here opens one.

// queuedSecretsExpr is the JSON text of runs.queued_input's `secrets`
// object, or NULL when there is none. The CASE keeps SQLite's JSON functions
// off a value that is not JSON: they raise an error on one, which would fail
// the whole survey for a single damaged row.
func (d Dialect) queuedSecretsExpr() string {
	if d == Postgres {
		return `CASE WHEN jsonb_typeof(queued_input->'secrets') = 'object' THEN (queued_input->'secrets')::text END`
	}
	return `CASE WHEN json_valid(queued_input) THEN
		CASE WHEN json_type(queued_input, '$.secrets') = 'object' THEN json_extract(queued_input, '$.secrets') END
	END`
}

// UserTOTPSealedList returns every user's sealed TOTP secret.
func UserTOTPSealedList(ctx context.Context, db DB) ([]store.TOTPSealedRow, error) {
	rows, err := db.Query(ctx, `SELECT tenant_id, subject, sealed FROM user_totp ORDER BY tenant_id, subject`)
	if err != nil {
		return nil, fmt.Errorf("user totp list: %w", err)
	}
	defer rows.Close()
	var out []store.TOTPSealedRow
	for rows.Next() {
		var r store.TOTPSealedRow
		if err := rows.Scan(&r.TenantID, &r.Subject, &r.Sealed); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// OperatorTokenHashList returns every token valid at now.
func OperatorTokenHashList(ctx context.Context, db DB, now time.Time) ([]store.TokenHashRow, error) {
	at := db.Dialect().TimeArg(now)
	rows, err := db.Query(ctx, `SELECT def_id, tenant_id, subject, token_hash FROM operator_token_defs
		WHERE (retired_at IS NULL OR retired_at > ?) AND (expires_at IS NULL OR expires_at > ?) ORDER BY def_id`, at, at)
	if err != nil {
		return nil, fmt.Errorf("operator token hash list: %w", err)
	}
	defer rows.Close()
	var out []store.TokenHashRow
	for rows.Next() {
		var r store.TokenHashRow
		if err := rows.Scan(&r.DefID, &r.TenantID, &r.Subject, &r.TokenHash); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// QueuedSecretsList returns every run's stored sealed secrets.
func QueuedSecretsList(ctx context.Context, db DB) ([]store.QueuedSecretsRow, error) {
	expr := db.Dialect().queuedSecretsExpr()
	rows, err := db.Query(ctx, `SELECT id, COALESCE(tenant_id, ''), `+expr+`
		FROM runs WHERE queued_input IS NOT NULL AND `+expr+` IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("queued secrets list: %w", err)
	}
	defer rows.Close()
	var out []store.QueuedSecretsRow
	for rows.Next() {
		var r store.QueuedSecretsRow
		if err := rows.Scan(&r.RunID, &r.TenantID, &r.Secrets); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// OIDCSigningKeyListAll returns the signing keys of every algorithm.
func OIDCSigningKeyListAll(ctx context.Context, db DB) ([]store.OIDCSigningKeyRow, error) {
	d := db.Dialect()
	rows, err := db.Query(ctx, `SELECT alg, kid, public_jwk, private_sealed, created_at, active_at, generation FROM (
			SELECT '`+store.OIDCAlgES256+`' AS alg, kid, public_jwk, private_sealed, created_at, active_at, generation FROM oidc_signing_keys
			UNION ALL
			SELECT alg, kid, public_jwk, private_sealed, created_at, active_at, generation FROM oidc_alg_signing_keys
		) k ORDER BY alg, kid`)
	if err != nil {
		return nil, fmt.Errorf("oidc_signing_key list all: %w", err)
	}
	defer rows.Close()
	var out []store.OIDCSigningKeyRow
	for rows.Next() {
		var k store.OIDCSigningKeyRow
		if err := rows.Scan(&k.Alg, &k.KID, &k.PublicJWK, &k.PrivateSealed, d.TimeDest(&k.CreatedAt), d.TimeDest(&k.ActiveAt), &k.Generation); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// recoveryPepperExpr is the pepper id in front of a stored recovery-code
// hash: `<pepper id>:<64 hex digits>`, or "" for a hash stored bare.
func (d Dialect) recoveryPepperExpr() string {
	if d == Postgres {
		return `substr(code_hash, 1, greatest(length(code_hash) - 65, 0))`
	}
	return `substr(code_hash, 1, max(length(code_hash) - 65, 0))`
}

const (
	passwordRows     = `user_credentials WHERE kind = '` + store.CredentialKindPassword + `'`
	recoveryCodeRows = `user_recovery_codes WHERE used_at IS NULL`
)

// UserCredentialPepperCounts counts passwords by pepper id.
func UserCredentialPepperCounts(ctx context.Context, db DB) (map[string]int64, error) {
	return pepperCounts(ctx, db, "pepper_kid", passwordRows)
}

// UserCredentialPepperHolders lists who has a password under which pepper.
func UserCredentialPepperHolders(ctx context.Context, db DB) ([]store.PepperHolder, error) {
	return pepperHolders(ctx, db, "pepper_kid", passwordRows)
}

// UserRecoveryCodePepperCounts counts unused recovery codes by pepper id.
func UserRecoveryCodePepperCounts(ctx context.Context, db DB) (map[string]int64, error) {
	return pepperCounts(ctx, db, db.Dialect().recoveryPepperExpr(), recoveryCodeRows)
}

// UserRecoveryCodePepperHolders lists who has unused codes under which pepper.
func UserRecoveryCodePepperHolders(ctx context.Context, db DB) ([]store.PepperHolder, error) {
	return pepperHolders(ctx, db, db.Dialect().recoveryPepperExpr(), recoveryCodeRows)
}

func pepperCounts(ctx context.Context, db DB, kidExpr, from string) (map[string]int64, error) {
	rows, err := db.Query(ctx, `SELECT `+kidExpr+` AS kid, COUNT(*) FROM `+from+` GROUP BY 1`)
	if err != nil {
		return nil, fmt.Errorf("pepper counts: %w", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var kid string
		var n int64
		if err := rows.Scan(&kid, &n); err != nil {
			return nil, err
		}
		out[kid] = n
	}
	return out, rows.Err()
}

func pepperHolders(ctx context.Context, db DB, kidExpr, from string) ([]store.PepperHolder, error) {
	rows, err := db.Query(ctx, `SELECT tenant_id, subject, `+kidExpr+` AS kid, COUNT(*) FROM `+from+`
		GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`)
	if err != nil {
		return nil, fmt.Errorf("pepper holders: %w", err)
	}
	defer rows.Close()
	var out []store.PepperHolder
	for rows.Next() {
		var h store.PepperHolder
		if err := rows.Scan(&h.TenantID, &h.Subject, &h.PepperKID, &h.Rows); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// CredentialDefReseal replaces a credential's definition only while it is
// still the one row was read with.
func CredentialDefReseal(ctx context.Context, db DB, row credentialdef.Row, definition json.RawMessage) (bool, error) {
	arg := db.Dialect().JSONArg()
	n, err := db.Exec(ctx, `UPDATE credential_defs SET definition = `+arg+`
		WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND name = ? AND definition = `+arg,
		string(definition), row.TenantID, row.Scope, row.ScopeID, row.Name, string(row.Definition))
	return written(n, err, "credential")
}

// UserTOTPReseal replaces a sealed TOTP secret only while it is still row's.
func UserTOTPReseal(ctx context.Context, db DB, row store.TOTPSealedRow, sealed string) (bool, error) {
	n, err := db.Exec(ctx, `UPDATE user_totp SET sealed = ? WHERE tenant_id = ? AND subject = ? AND sealed = ?`,
		sealed, row.TenantID, row.Subject, row.Sealed)
	return written(n, err, "user totp")
}

// OIDCSigningKeyReseal replaces a sealed signing key only while it is still
// row's.
func OIDCSigningKeyReseal(ctx context.Context, db DB, row store.OIDCSigningKeyRow, sealed string) (bool, error) {
	if row.Alg != store.OIDCAlgES256 {
		n, err := db.Exec(ctx, `UPDATE oidc_alg_signing_keys SET private_sealed = ? WHERE alg = ? AND kid = ? AND private_sealed = ?`,
			sealed, row.Alg, row.KID, row.PrivateSealed)
		return written(n, err, "oidc_signing_key")
	}
	n, err := db.Exec(ctx, `UPDATE oidc_signing_keys SET private_sealed = ? WHERE kid = ? AND private_sealed = ?`,
		sealed, row.KID, row.PrivateSealed)
	return written(n, err, "oidc_signing_key")
}

// QueuedSecretsReseal replaces the secrets inside a queued run's request only
// while they are still row's. A run that started or ended meanwhile has no
// stored request any more, so nothing matches.
func QueuedSecretsReseal(ctx context.Context, db DB, row store.QueuedSecretsRow, secrets string) (bool, error) {
	d := db.Dialect()
	set, same := `json_set(queued_input, '$.secrets', json(?))`, `(`+d.queuedSecretsExpr()+`) = ?`
	if d == Postgres {
		set, same = `jsonb_set(queued_input, '{secrets}', ?::jsonb)`, `queued_input->'secrets' = ?::jsonb`
	}
	n, err := db.Exec(ctx, `UPDATE runs SET queued_input = `+set+` WHERE id = ? AND queued_input IS NOT NULL AND `+same,
		secrets, row.RunID, row.Secrets)
	return written(n, err, "queued secrets")
}

func written(n int64, err error, what string) (bool, error) {
	if err != nil {
		return false, fmt.Errorf("%s reseal: %w", what, err)
	}
	return n > 0, nil
}
