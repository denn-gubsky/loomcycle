package sqlshared

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC ID part C: the runtime-wide id_token signing keys. The private half is
// stored sealed; this layer never sees it in the clear. ES256 keys are in
// oidc_signing_keys, every other algorithm's in oidc_alg_signing_keys, where
// an older server never meets them (migration 0192).

// OIDCSigningKeyCreate inserts a signing key.
func OIDCSigningKeyCreate(ctx context.Context, db DB, row store.OIDCSigningKeyRow) error {
	if row.Alg == "" || row.KID == "" || row.PublicJWK == "" || row.PrivateSealed == "" || row.CreatedAt.IsZero() || row.ActiveAt.IsZero() {
		return errors.New("oidc_signing_key: alg, kid, public_jwk, private_sealed, created_at and active_at are required")
	}
	d := db.Dialect()
	q := `INSERT INTO oidc_signing_keys (kid, public_jwk, private_sealed, created_at, active_at, generation)
		VALUES (?, ?, ?, ?, ?, ?)`
	args := []any{row.KID, row.PublicJWK, row.PrivateSealed, d.TimeArg(row.CreatedAt), d.TimeArg(row.ActiveAt), row.Generation}
	if row.Alg != store.OIDCAlgES256 {
		q = `INSERT INTO oidc_alg_signing_keys (kid, public_jwk, private_sealed, created_at, active_at, generation, alg)
		VALUES (?, ?, ?, ?, ?, ?, ?)`
		args = append(args, row.Alg)
	}
	_, err := db.Exec(ctx, q, args...)
	if IsUniqueViolation(err) {
		return &store.ErrConflict{Kind: "oidc_signing_key", ID: row.KID}
	}
	if err != nil {
		return fmt.Errorf("oidc_signing_key insert: %w", err)
	}
	return nil
}

// OIDCSigningKeyList returns the signing keys of one algorithm, by active_at
// then kid.
func OIDCSigningKeyList(ctx context.Context, db DB, alg string) ([]store.OIDCSigningKeyRow, error) {
	d := db.Dialect()
	q := `SELECT kid, public_jwk, private_sealed, created_at, active_at, generation
		FROM oidc_signing_keys ORDER BY active_at, kid`
	var args []any
	if alg != store.OIDCAlgES256 {
		q = `SELECT kid, public_jwk, private_sealed, created_at, active_at, generation
		FROM oidc_alg_signing_keys WHERE alg = ? ORDER BY active_at, kid`
		args = append(args, alg)
	}
	rows, err := db.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("oidc_signing_key list: %w", err)
	}
	defer rows.Close()
	var out []store.OIDCSigningKeyRow
	for rows.Next() {
		k := store.OIDCSigningKeyRow{Alg: alg}
		if err := rows.Scan(&k.KID, &k.PublicJWK, &k.PrivateSealed, d.TimeDest(&k.CreatedAt), d.TimeDest(&k.ActiveAt), &k.Generation); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// OIDCSigningKeyDelete removes a signing key of one algorithm.
func OIDCSigningKeyDelete(ctx context.Context, db DB, alg, kid string) error {
	if alg != store.OIDCAlgES256 {
		_, err := db.Exec(ctx, `DELETE FROM oidc_alg_signing_keys WHERE alg = ? AND kid = ?`, alg, kid)
		return err
	}
	_, err := db.Exec(ctx, `DELETE FROM oidc_signing_keys WHERE kid = ?`, kid)
	return err
}
