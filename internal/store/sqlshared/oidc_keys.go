package sqlshared

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC ID part C: the runtime-wide id_token signing keys. The private half is
// stored sealed; this layer never sees it in the clear.

// OIDCSigningKeyCreate inserts a signing key.
func OIDCSigningKeyCreate(ctx context.Context, db DB, row store.OIDCSigningKeyRow) error {
	if row.KID == "" || row.PublicJWK == "" || row.PrivateSealed == "" || row.CreatedAt.IsZero() || row.ActiveAt.IsZero() {
		return errors.New("oidc_signing_key: kid, public_jwk, private_sealed, created_at and active_at are required")
	}
	d := db.Dialect()
	_, err := db.Exec(ctx, `INSERT INTO oidc_signing_keys (kid, public_jwk, private_sealed, created_at, active_at, generation)
		VALUES (?, ?, ?, ?, ?, ?)`, row.KID, row.PublicJWK, row.PrivateSealed, d.TimeArg(row.CreatedAt), d.TimeArg(row.ActiveAt), row.Generation)
	if IsUniqueViolation(err) {
		return &store.ErrConflict{Kind: "oidc_signing_key", ID: row.KID}
	}
	if err != nil {
		return fmt.Errorf("oidc_signing_key insert: %w", err)
	}
	return nil
}

// OIDCSigningKeyList returns every signing key, by active_at then kid.
func OIDCSigningKeyList(ctx context.Context, db DB) ([]store.OIDCSigningKeyRow, error) {
	d := db.Dialect()
	rows, err := db.Query(ctx, `SELECT kid, public_jwk, private_sealed, created_at, active_at, generation
		FROM oidc_signing_keys ORDER BY active_at, kid`)
	if err != nil {
		return nil, fmt.Errorf("oidc_signing_key list: %w", err)
	}
	defer rows.Close()
	var out []store.OIDCSigningKeyRow
	for rows.Next() {
		var k store.OIDCSigningKeyRow
		if err := rows.Scan(&k.KID, &k.PublicJWK, &k.PrivateSealed, d.TimeDest(&k.CreatedAt), d.TimeDest(&k.ActiveAt), &k.Generation); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// OIDCSigningKeyDelete removes a signing key.
func OIDCSigningKeyDelete(ctx context.Context, db DB, kid string) error {
	_, err := db.Exec(ctx, `DELETE FROM oidc_signing_keys WHERE kid = ?`, kid)
	return err
}
