package sqlshared

import (
	"context"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The provider accounts that were unlinked from their user
// (store.UserIdentityUnlinkRow), and the explicit link that lets one back in.

const identityUnlinkCols = `tenant_id, gate, issuer, external_subject, subject, unlinked_at, by_operator, landed_by`

// UserIdentityUnlink removes the subject's identity at gate, remembers the
// account and ends the subject's open invitations at the gate.
func UserIdentityUnlink(ctx context.Context, db DB, tenantID, subject, gate string, byOperator bool, at time.Time) ([]store.GateInvitationRow, bool, error) {
	var ended []store.GateInvitationRow
	err := db.InTx(ctx, func(tx Querier) error {
		// The lock before any invitation row, as holdInvitedUser asks. Whether
		// it found a user to hold does not matter: a disabled one's
		// invitations cannot be redeemed. It is a write, so a transaction on
		// SQLite does not start with a read.
		if _, err := holdInvitedUser(ctx, tx, tenantID, subject); err != nil {
			return err
		}
		var issuer, external, landedBy string
		// One row at most: a subject holds one identity at a gate.
		if err := tx.QueryRow(ctx, `DELETE FROM user_identities WHERE tenant_id = ? AND subject = ? AND gate = ?
			RETURNING issuer, external_subject, landed_by`, tenantID, subject, gate).Scan(&issuer, &external, &landedBy); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO user_identity_unlinks (`+identityUnlinkCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (tenant_id, gate, issuer, external_subject)
			DO UPDATE SET subject = excluded.subject, unlinked_at = excluded.unlinked_at, by_operator = excluded.by_operator,
				landed_by = excluded.landed_by`,
			tenantID, gate, issuer, external, subject, tx.Dialect().TimeArg(at), byOperator, landedBy); err != nil {
			return err
		}
		var err error
		ended, err = endOpenInvitations(ctx, tx, tenantID, subject, gate, at)
		return err
	})
	if IsNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("user identity unlink: %w", err)
	}
	return ended, true, nil
}

// UserIdentityCreate inserts an identity a gate links by itself, unless the
// account was unlinked.
func UserIdentityCreate(ctx context.Context, db DB, row store.UserIdentityRow) error {
	return createIdentity(ctx, db, row, func(tx Querier) error {
		_, err := linkIdentity(ctx, tx, row, func(store.UserIdentityUnlinkRow) bool { return false })
		return err
	})
}

// UserIdentityLink inserts an identity somebody asked for by name, and forgets
// that the account was unlinked where they may bring it back: an operator any,
// its user one they unlinked themselves.
func UserIdentityLink(ctx context.Context, db DB, row store.UserIdentityRow, byOperator bool) error {
	return createIdentity(ctx, db, row, func(tx Querier) error {
		gone, err := linkIdentity(ctx, tx, row, func(u store.UserIdentityUnlinkRow) bool {
			return byOperator || (!u.ByOperator && u.Subject == row.Subject)
		})
		if err != nil || gone == nil || row.LandedBy == store.IdentityLandedByClaim ||
			(byOperator && gone.LandedBy != store.IdentityLandedByClaim) {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE user_identities SET landed_by = ? WHERE gate = ? AND issuer = ? AND external_subject = ?`,
			gone.LandedBy, row.Gate, row.Issuer, row.ExternalSubject)
		return err
	})
}

func createIdentity(ctx context.Context, db DB, row store.UserIdentityRow, link func(Querier) error) error {
	err := db.InTx(ctx, link)
	if IsUniqueViolation(err) {
		return &store.ErrConflict{Kind: "user_identity", ID: row.ExternalSubject}
	}
	if err != nil {
		return fmt.Errorf("user identity create: %w", err)
	}
	return nil
}

// linkIdentity inserts an identity in tx. When the account was unlinked,
// mayBringBack decides: the unlink is forgotten and returned, or
// store.ErrIdentityUnlinked is returned and the caller rolls back.
//
// The insert comes first. On Postgres it waits for an unlink of the same
// account that is still in flight (the unique index), so what is read after it
// includes that unlink; read before it, the two could pass each other.
func linkIdentity(ctx context.Context, tx Querier, row store.UserIdentityRow, mayBringBack func(store.UserIdentityUnlinkRow) bool) (*store.UserIdentityUnlinkRow, error) {
	d := tx.Dialect()
	if _, err := tx.Exec(ctx, `INSERT INTO user_identities
		(tenant_id, subject, gate, issuer, external_subject, email, email_verified, created_at, last_login_at, landed_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.TenantID, row.Subject, row.Gate, row.Issuer, row.ExternalSubject, row.Email, row.EmailVerified,
		d.TimeArg(orNow(row.CreatedAt)), nullTimeArg(d, row.LastLoginAt), row.LandedBy); err != nil {
		return nil, err
	}
	gone, err := scanIdentityUnlink(d, tx.QueryRow(ctx, `DELETE FROM user_identity_unlinks
		WHERE tenant_id = ? AND gate = ? AND issuer = ? AND external_subject = ?
		RETURNING `+identityUnlinkCols, row.TenantID, row.Gate, row.Issuer, row.ExternalSubject))
	switch {
	case IsNoRows(err):
		return nil, nil
	case err != nil:
		return nil, err
	case !mayBringBack(gone):
		return nil, store.ErrIdentityUnlinked
	}
	return &gone, nil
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
	err := r.Scan(&out.TenantID, &out.Gate, &out.Issuer, &out.ExternalSubject, &out.Subject, d.TimeDest(&out.UnlinkedAt), &out.ByOperator, &out.LandedBy)
	return out, err
}

// UserIdentityUnlinkListSubject returns the accounts unlinked from the
// subject, by gate and latest first.
func UserIdentityUnlinkListSubject(ctx context.Context, db DB, tenantID, subject string) ([]store.UserIdentityUnlinkRow, error) {
	return listIdentityUnlinks(ctx, db, ` WHERE tenant_id = ? AND subject = ?
		ORDER BY gate, unlinked_at DESC, issuer, external_subject`, tenantID, subject)
}

// UserIdentityUnlinkListAccount returns the account's unlinks in every tenant,
// latest first.
func UserIdentityUnlinkListAccount(ctx context.Context, db DB, gate, issuer, externalSubject string) ([]store.UserIdentityUnlinkRow, error) {
	return listIdentityUnlinks(ctx, db, ` WHERE gate = ? AND issuer = ? AND external_subject = ?
		ORDER BY unlinked_at DESC, tenant_id`, gate, issuer, externalSubject)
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
		n, err := tx.Exec(ctx, `INSERT INTO user_identity_unlinks (`+identityUnlinkCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (tenant_id, gate, issuer, external_subject) DO NOTHING`,
			row.TenantID, row.Gate, row.Issuer, row.ExternalSubject, row.Subject, tx.Dialect().TimeArg(row.UnlinkedAt), row.ByOperator, row.LandedBy)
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
