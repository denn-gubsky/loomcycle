package sqlshared

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IV: gate invitations (store.GateInvitationStore). Each transaction here
// starts with a write, so SQLite's deferred one holds the write lock from its
// first statement.

const gateInvitationCols = `id, tenant_id, gate, issuer, email_norm, subject, note, created_by, issued_by_manager,
	created_at, expires_at, used_at, used_subject, ended_at`

const gateInvitationSelect = `SELECT ` + gateInvitationCols + ` FROM gate_invitations`

// gateInvitationOpen is the predicate of the partial unique index
// gate_invitations_open: the invitation still holds its (gate, address).
const gateInvitationOpen = `used_at IS NULL AND ended_at IS NULL`

func scanGateInvitation(d Dialect, r Row) (store.GateInvitationRow, error) {
	var out store.GateInvitationRow
	err := r.Scan(&out.ID, &out.TenantID, &out.Gate, &out.Issuer, &out.EmailNorm, &out.Subject, &out.Note, &out.CreatedBy, &out.IssuedByManager,
		d.TimeDest(&out.CreatedAt), d.TimeDest(&out.ExpiresAt), &nullTimeDest{&out.UsedAt}, &out.UsedSubject, &nullTimeDest{&out.EndedAt})
	return out, err
}

func gateInvitationQuery(ctx context.Context, q Querier, where string, args ...any) ([]store.GateInvitationRow, error) {
	rows, err := q.Query(ctx, gateInvitationSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.GateInvitationRow{}
	for rows.Next() {
		r, err := scanGateInvitation(q.Dialect(), rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GateInvitationCreate implements store.GateInvitationStore.
func GateInvitationCreate(ctx context.Context, db DB, n store.GateInvitationNew) error {
	inv := n.Invitation
	if inv.ID == "" || inv.Gate == "" || inv.Issuer == "" || inv.EmailNorm == "" || inv.Subject == "" || inv.CreatedAt.IsZero() || inv.ExpiresAt.IsZero() {
		return errors.New("gate invitation create: id, gate, issuer, address, subject, created_at and expires_at are required")
	}
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		if n.User != nil {
			if err := gateInvitationUser(ctx, tx, n); err != nil {
				return err
			}
		} else if ok, err := holdInvitedUser(ctx, tx, inv.TenantID, inv.Subject); err != nil {
			return err
		} else if !ok {
			return &store.ErrNotFound{Kind: "user", ID: inv.Subject}
		}
		_, err := tx.Exec(ctx, `INSERT INTO gate_invitations
			(id, tenant_id, gate, issuer, email_norm, subject, note, created_by, issued_by_manager, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			inv.ID, inv.TenantID, inv.Gate, inv.Issuer, inv.EmailNorm, inv.Subject, inv.Note, inv.CreatedBy, inv.IssuedByManager,
			d.TimeArg(inv.CreatedAt), d.TimeArg(inv.ExpiresAt))
		if IsUniqueViolation(err) {
			return &store.ErrConflict{Kind: "gate_invitation", ID: inv.ID}
		}
		if err != nil {
			return err
		}
		var linked int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM user_identities WHERE tenant_id = ? AND subject = ? AND gate = ?`,
			inv.TenantID, inv.Subject, inv.Gate).Scan(&linked); err != nil {
			return fmt.Errorf("identity: %w", err)
		}
		if linked > 0 {
			return &store.ErrNotFound{Kind: "user", ID: inv.Subject}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("gate invitation create: %w", err)
	}
	return nil
}

// holdInvitedUser locks the user's row for the rest of the transaction and
// reports whether the user can be invited or signed in: it exists, and is
// neither disabled nor erased. The update changes nothing; it is the row lock
// both dialects have. A delete and an erasure write that row first and remove
// the user's invitations after it, so whichever of the two transactions comes
// second sees what the first did: a create that waited finds no user, a delete
// that waited finds the new invitation. Take this lock before any invitation
// row, as they do, or two transactions could wait for each other.
func holdInvitedUser(ctx context.Context, tx Querier, tenantID, subject string) (bool, error) {
	n, err := tx.Exec(ctx, `UPDATE users SET status = status
		WHERE tenant_id = ? AND subject = ? AND status <> 'disabled' AND erased_at IS NULL`, tenantID, subject)
	if err != nil {
		return false, fmt.Errorf("user: %w", err)
	}
	return n > 0, nil
}

// gateInvitationUser makes the invited user as UserCreate makes one (the
// tenant's bootstrap marker, then the row), with its budget and groups.
func gateInvitationUser(ctx context.Context, tx Querier, n store.GateInvitationNew) error {
	d, u := tx.Dialect(), *n.User
	if u.TenantID != n.Invitation.TenantID || u.Subject != n.Invitation.Subject {
		return errors.New("the user to make is not the one invited")
	}
	if !store.ValidUserAccessMode(u.AccessMode) {
		return fmt.Errorf("user: access_mode must be one of tenant|isolated, got %q", u.AccessMode)
	}
	if !store.ValidUserStatus(u.Status) {
		return fmt.Errorf("user: %q is not a status", u.Status)
	}
	at := d.TimeArg(u.CreatedAt)
	if _, err := tx.Exec(ctx, `INSERT INTO tenant_bootstraps (tenant_id, at, via) VALUES (?, ?, 'users')
		ON CONFLICT (tenant_id) DO NOTHING`, u.TenantID, at); err != nil {
		return fmt.Errorf("bootstrap marker: %w", err)
	}
	_, err := tx.Exec(ctx, `INSERT INTO users (tenant_id, subject, display_name, access_mode, status, created_at, created_by)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, u.TenantID, u.Subject, u.DisplayName, u.AccessMode, u.Status, at, u.CreatedBy)
	if IsUniqueViolation(err) {
		return &store.ErrConflict{Kind: "user", ID: u.Subject}
	}
	if err != nil {
		return fmt.Errorf("user: %w", err)
	}
	if b := n.Budget; b != nil {
		if _, err := tx.Exec(ctx, `INSERT INTO token_limits
			(tenant_id, scope, scope_id, soft_limit, hard_limit, updated_at, updated_by) VALUES (?, 'user', ?, ?, ?, ?, ?)
			ON CONFLICT (tenant_id, scope, scope_id) DO NOTHING`,
			u.TenantID, u.Subject, b.SoftLimit, b.HardLimit, at, b.UpdatedBy); err != nil {
			return fmt.Errorf("budget: %w", err)
		}
	}
	for _, g := range n.Groups {
		row := store.GroupMemberRow{TenantID: u.TenantID, GroupName: g, MemberKind: store.GroupMemberUser, MemberID: u.Subject, AddedBy: u.CreatedBy}
		if _, err := insertGroupMemberTx(ctx, tx, row, u.CreatedAt); err != nil {
			return fmt.Errorf("groups: %w", err)
		}
	}
	return nil
}

func gateInvitationOne(ctx context.Context, db DB, id, where string, args ...any) (store.GateInvitationRow, error) {
	out, err := scanGateInvitation(db.Dialect(), db.QueryRow(ctx, gateInvitationSelect+where, args...))
	if err != nil {
		return store.GateInvitationRow{}, NotFound(err, "gate_invitation", id)
	}
	return out, nil
}

// GateInvitationGet implements store.GateInvitationStore.
func GateInvitationGet(ctx context.Context, db DB, tenantID, id string) (store.GateInvitationRow, error) {
	return gateInvitationOne(ctx, db, id, ` WHERE tenant_id = ? AND id = ?`, tenantID, id)
}

// GateInvitationOpen implements store.GateInvitationStore.
func GateInvitationOpen(ctx context.Context, db DB, gate, emailNorm string) (store.GateInvitationRow, error) {
	return gateInvitationOne(ctx, db, "", ` WHERE gate = ? AND email_norm = ? AND `+gateInvitationOpen, gate, emailNorm)
}

// GateInvitationList implements store.GateInvitationStore.
func GateInvitationList(ctx context.Context, db DB, tenantID string, all bool) ([]store.GateInvitationRow, error) {
	where := ` WHERE tenant_id = ?`
	if !all {
		where += ` AND ` + gateInvitationOpen
	}
	return gateInvitationQuery(ctx, db, where+` ORDER BY created_at DESC, id`, tenantID)
}

// GateInvitationCountLive implements store.GateInvitationStore.
func GateInvitationCountLive(ctx context.Context, db DB, tenantID, subject string, now time.Time) (int, error) {
	var n int
	err := db.QueryRow(ctx, `SELECT COUNT(*) FROM gate_invitations WHERE tenant_id = ? AND subject = ? AND `+gateInvitationOpen+`
		AND expires_at > ?`, tenantID, subject, db.Dialect().TimeArg(now)).Scan(&n)
	return n, err
}

// GateInvitationListExpired implements store.GateInvitationStore.
func GateInvitationListExpired(ctx context.Context, db DB, now time.Time, limit int) ([]store.GateInvitationRow, error) {
	return gateInvitationQuery(ctx, db, ` WHERE `+gateInvitationOpen+` AND expires_at <= ? ORDER BY expires_at, id LIMIT ?`,
		db.Dialect().TimeArg(now), limit)
}

// GateInvitationEnd implements store.GateInvitationStore.
func GateInvitationEnd(ctx context.Context, db DB, tenantID, id string, at time.Time) (bool, error) {
	n, err := db.Exec(ctx, `UPDATE gate_invitations SET ended_at = ? WHERE tenant_id = ? AND id = ? AND `+gateInvitationOpen,
		db.Dialect().TimeArg(at), tenantID, id)
	if err != nil {
		return false, fmt.Errorf("gate invitation end: %w", err)
	}
	return n > 0, nil
}

// GateInvitationDeleteSpent implements store.GateInvitationStore. An open row
// has both times NULL, which no comparison matches.
func GateInvitationDeleteSpent(ctx context.Context, db DB, before time.Time) (int, error) {
	at := db.Dialect().TimeArg(before)
	n, err := db.Exec(ctx, `DELETE FROM gate_invitations WHERE used_at < ? OR ended_at < ?`, at, at)
	if err != nil {
		return 0, fmt.Errorf("gate invitation delete spent: %w", err)
	}
	return int(n), nil
}

// errNotRedeemed rolls a redemption back that found nothing to redeem.
var errNotRedeemed = errors.New("sqlshared: the invitation was not redeemed")

// GateInvitationRedeem implements store.GateInvitationStore.
func GateInvitationRedeem(ctx context.Context, db DB, id string, ident store.UserIdentityRow) ([]store.GateInvitationRow, bool, error) {
	var ended []store.GateInvitationRow
	err := db.InTx(ctx, func(tx Querier) error {
		at := tx.Dialect().TimeArg(ident.CreatedAt)
		if ok, err := holdInvitedUser(ctx, tx, ident.TenantID, ident.Subject); err != nil {
			return err
		} else if !ok {
			return errNotRedeemed
		}
		// Taking the invitation decides: a second sign-in at the same moment
		// has waited for the user's row above, and finds this one used.
		var inv store.GateInvitationRow
		err := tx.QueryRow(ctx, `UPDATE gate_invitations SET used_at = ?, used_subject = ?
			WHERE id = ? AND tenant_id = ? AND subject = ? AND gate = ? AND `+gateInvitationOpen+` AND expires_at > ?
			RETURNING created_at, issued_by_manager`,
			at, ident.ExternalSubject, id, ident.TenantID, ident.Subject, ident.Gate, at).Scan(tx.Dialect().TimeDest(&inv.CreatedAt), &inv.IssuedByManager)
		if IsNoRows(err) {
			return errNotRedeemed
		}
		if err != nil {
			return err
		}
		_, err = linkIdentity(ctx, tx, ident, inv.BringsBack)
		if IsUniqueViolation(err) || errors.Is(err, store.ErrIdentityUnlinked) {
			return errNotRedeemed
		}
		if err != nil {
			return fmt.Errorf("identity: %w", err)
		}
		ended, err = endOpenInvitations(ctx, tx, ident.TenantID, ident.Subject, ident.Gate, ident.CreatedAt)
		return err
	})
	if errors.Is(err, errNotRedeemed) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("gate invitation redeem: %w", err)
	}
	return ended, true, nil
}

// endOpenInvitations ends the user's open invitations at gate and returns them
// as they were. The caller holds the user's row (holdInvitedUser).
func endOpenInvitations(ctx context.Context, tx Querier, tenantID, subject, gate string, at time.Time) ([]store.GateInvitationRow, error) {
	const open = ` WHERE tenant_id = ? AND subject = ? AND gate = ? AND ` + gateInvitationOpen
	ended, err := gateInvitationQuery(ctx, tx, open+` ORDER BY id`, tenantID, subject, gate)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE gate_invitations SET ended_at = ?`+open, tx.Dialect().TimeArg(at), tenantID, subject, gate)
	return ended, err
}
