package sqlshared

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC ID part C: the secrets of a confidential ClientDef. Kept apart from
// client_defs so a new definition version never touches a secret, and a
// rotation never makes a new version.

// ClientSecretRotate adds a secret and cuts every other live one off at
// oldExpiresAt, in one transaction, so no moment has the new secret without
// the old one's end being set.
func ClientSecretRotate(ctx context.Context, db DB, row store.ClientSecretRow, oldExpiresAt time.Time) error {
	if row.ClientID == "" || row.SecretHash == "" || oldExpiresAt.IsZero() {
		return errors.New("client_secret: client_id, secret_hash and the old secrets' end are required")
	}
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now().UTC()
	}
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		if _, err := tx.Exec(ctx, `UPDATE client_secrets SET expires_at = ?
			WHERE client_id = ? AND (expires_at IS NULL OR expires_at > ?)`,
			d.TimeArg(oldExpiresAt), row.ClientID, d.TimeArg(oldExpiresAt)); err != nil {
			return err
		}
		var exp any
		if !row.ExpiresAt.IsZero() {
			exp = d.TimeArg(row.ExpiresAt)
		}
		_, err := tx.Exec(ctx, `INSERT INTO client_secrets (secret_hash, client_id, created_at, expires_at, created_by)
			VALUES (?, ?, ?, ?, ?)`, row.SecretHash, row.ClientID, d.TimeArg(row.CreatedAt), exp, row.CreatedBy)
		return err
	})
	if err != nil {
		return fmt.Errorf("client_secret rotate: %w", err)
	}
	return nil
}

// ClientSecretsLive returns the client's live secrets, newest first.
func ClientSecretsLive(ctx context.Context, db DB, clientID string, now time.Time) ([]store.ClientSecretRow, error) {
	d := db.Dialect()
	rows, err := db.Query(ctx, `SELECT secret_hash, client_id, created_at, expires_at, created_by FROM client_secrets
		WHERE client_id = ? AND (expires_at IS NULL OR expires_at > ?) ORDER BY created_at DESC, secret_hash`,
		clientID, d.TimeArg(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.ClientSecretRow
	for rows.Next() {
		var r store.ClientSecretRow
		if err := rows.Scan(&r.SecretHash, &r.ClientID, d.TimeDest(&r.CreatedAt), &nullTimeDest{&r.ExpiresAt}, &r.CreatedBy); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClientSecretsExpire ends every secret of the client live at `at`.
func ClientSecretsExpire(ctx context.Context, db DB, clientID string, at time.Time) (int64, error) {
	d := db.Dialect()
	return db.Exec(ctx, `UPDATE client_secrets SET expires_at = ? WHERE client_id = ? AND (expires_at IS NULL OR expires_at > ?)`,
		d.TimeArg(at), clientID, d.TimeArg(at))
}
