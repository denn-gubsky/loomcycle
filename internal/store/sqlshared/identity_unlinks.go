package sqlshared

import (
	"context"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The provider accounts that were unlinked from their user
// (store.UserIdentityUnlinkRow), and the explicit link that lets one back in.

const identityUnlinkCols = `tenant_id, gate, issuer, external_subject, subject, unlinked_at, by_operator`

// UserIdentityUnlink removes the subject's identity at gate and remembers the
// account. The delete comes first: a transaction that reads first can deadlock
// on SQLite when it goes on to write.
func UserIdentityUnlink(ctx context.Context, db DB, tenantID, subject, gate string, byOperator bool, at time.Time) ([]store.GateInvitationRow, bool, error) {
	err := db.InTx(ctx, func(tx Querier) error {
		var issuer, external string
		// One row at most: a subject holds one identity at a gate.
		if err := tx.QueryRow(ctx, `DELETE FROM user_identities WHERE tenant_id = ? AND subject = ? AND gate = ?
			RETURNING issuer, external_subject`, tenantID, subject, gate).Scan(&issuer, &external); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO user_identity_unlinks (`+identityUnlinkCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (tenant_id, gate, issuer, external_subject)
			DO UPDATE SET subject = excluded.subject, unlinked_at = excluded.unlinked_at, by_operator = excluded.by_operator`,
			tenantID, gate, issuer, external, subject, tx.Dialect().TimeArg(at), byOperator)
		return err
	})
	if IsNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("user identity unlink: %w", err)
	}
	return nil, true, nil
}

// UserIdentityLink inserts an identity somebody asked for by name, and forgets
// that the account was unlinked.
func UserIdentityLink(ctx context.Context, db DB, row store.UserIdentityRow, byOperator bool) error {
	err := db.InTx(ctx, func(tx Querier) error { return linkIdentity(ctx, tx, row) })
	if IsUniqueViolation(err) {
		return &store.ErrConflict{Kind: "user_identity", ID: row.ExternalSubject}
	}
	if err != nil {
		return fmt.Errorf("user identity link: %w", err)
	}
	return nil
}

// linkIdentity is the two writes of an explicit link, in tx.
func linkIdentity(ctx context.Context, tx Querier, row store.UserIdentityRow) error {
	if _, err := tx.Exec(ctx, `DELETE FROM user_identity_unlinks
		WHERE tenant_id = ? AND gate = ? AND issuer = ? AND external_subject = ?`,
		row.TenantID, row.Gate, row.Issuer, row.ExternalSubject); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO user_identities
		(tenant_id, subject, gate, issuer, external_subject, email, email_verified, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		row.TenantID, row.Subject, row.Gate, row.Issuer, row.ExternalSubject, row.Email, row.EmailVerified,
		tx.Dialect().TimeArg(row.CreatedAt))
	return err
}

// UserIdentityUnlinked returns the account's row when it was unlinked in the
// tenant and not linked again since.
func UserIdentityUnlinked(ctx context.Context, db DB, tenantID, gate, issuer, externalSubject string) (store.UserIdentityUnlinkRow, bool, error) {
	r, err := scanIdentityUnlink(db.Dialect(), db.QueryRow(ctx, `SELECT `+identityUnlinkCols+` FROM user_identity_unlinks
		WHERE tenant_id = ? AND gate = ? AND issuer = ? AND external_subject = ?`, tenantID, gate, issuer, externalSubject))
	if IsNoRows(err) {
		return store.UserIdentityUnlinkRow{}, false, nil
	}
	if err != nil {
		return store.UserIdentityUnlinkRow{}, false, fmt.Errorf("user identity unlinked: %w", err)
	}
	return r, true, nil
}

func scanIdentityUnlink(d Dialect, r Row) (store.UserIdentityUnlinkRow, error) {
	var out store.UserIdentityUnlinkRow
	err := r.Scan(&out.TenantID, &out.Gate, &out.Issuer, &out.ExternalSubject, &out.Subject, d.TimeDest(&out.UnlinkedAt), &out.ByOperator)
	return out, err
}

// UserIdentityUnlinkListSubject returns the accounts unlinked from the
// subject, by gate and latest first.
func UserIdentityUnlinkListSubject(ctx context.Context, db DB, tenantID, subject string) ([]store.UserIdentityUnlinkRow, error) {
	return listIdentityUnlinks(ctx, db, ` WHERE tenant_id = ? AND subject = ?
		ORDER BY gate, unlinked_at DESC, issuer, external_subject`, tenantID, subject)
}

// UserIdentityUnlinkListAll returns every tenant's unlinked accounts.
func UserIdentityUnlinkListAll(ctx context.Context, db DB) ([]store.UserIdentityUnlinkRow, error) {
	return listIdentityUnlinks(ctx, db, ` ORDER BY tenant_id, gate, issuer, external_subject`)
}

func listIdentityUnlinks(ctx context.Context, db DB, where string, args ...any) ([]store.UserIdentityUnlinkRow, error) {
	rows, err := db.Query(ctx, `SELECT `+identityUnlinkCols+` FROM user_identity_unlinks`+where, args...)
	if err != nil {
		return nil, fmt.Errorf("user identity unlink list: %w", err)
	}
	defer rows.Close()
	out := []store.UserIdentityUnlinkRow{}
	for rows.Next() {
		r, err := scanIdentityUnlink(db.Dialect(), rows)
		if err != nil {
			return nil, fmt.Errorf("user identity unlink list scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SnapshotRestoreIdentityUnlink writes a carried row unless this deployment
// knows better: it has a row of its own for the account, somebody linked the
// account here, or the user was erased here and nothing may name them again.
func SnapshotRestoreIdentityUnlink(ctx context.Context, db DB, row store.UserIdentityUnlinkRow) error {
	return db.InTx(ctx, func(tx Querier) error {
		n, err := tx.Exec(ctx, `INSERT INTO user_identity_unlinks (`+identityUnlinkCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (tenant_id, gate, issuer, external_subject) DO NOTHING`,
			row.TenantID, row.Gate, row.Issuer, row.ExternalSubject, row.Subject, tx.Dialect().TimeArg(row.UnlinkedAt), row.ByOperator)
		if err != nil {
			return fmt.Errorf("snapshot restore identity unlink: %w", err)
		}
		if n == 0 {
			return nil
		}
		// Written first and taken back, so the transaction starts with a write.
		if _, err := tx.Exec(ctx, `DELETE FROM user_identity_unlinks
			WHERE tenant_id = ? AND gate = ? AND issuer = ? AND external_subject = ?
			AND (EXISTS (SELECT 1 FROM user_identities i WHERE i.gate = user_identity_unlinks.gate
					AND i.issuer = user_identity_unlinks.issuer AND i.external_subject = user_identity_unlinks.external_subject)
				OR EXISTS (SELECT 1 FROM users u WHERE u.tenant_id = user_identity_unlinks.tenant_id
					AND u.subject = user_identity_unlinks.subject AND u.erased_at IS NOT NULL))`,
			row.TenantID, row.Gate, row.Issuer, row.ExternalSubject); err != nil {
			return fmt.Errorf("snapshot restore identity unlink: %w", err)
		}
		return nil
	})
}
