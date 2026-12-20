package sqlshared

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IP: guest memberships (store.GuestStore). Each transaction here starts
// with a write, so SQLite's deferred one holds the write lock from its first
// statement.

// homeActive is true for a membership g whose home users row h is active and
// the account it was admitted from.
const homeActive = `(h.status = 'active' AND h.erased_at IS NULL AND h.created_at = g.home_created_at)`

const guestSelect = `SELECT g.tenant_id, g.subject, g.home_tenant, g.home_subject, g.expires_at, g.note,
	g.created_at, g.created_by, g.ended_at, g.end_reason,
	COALESCE(u.display_name, ''), COALESCE(u.access_mode, ''), COALESCE(u.status, ''),
	CASE WHEN ` + homeActive + ` THEN 1 ELSE 0 END
	FROM guest_memberships g
	LEFT JOIN users u ON u.tenant_id = g.tenant_id AND u.subject = g.subject
	LEFT JOIN users h ON h.tenant_id = g.home_tenant AND h.subject = g.home_subject`

func scanGuest(d Dialect, r Row) (store.GuestRow, error) {
	var out store.GuestRow
	var home int
	err := r.Scan(&out.TenantID, &out.Subject, &out.HomeTenant, &out.HomeSubject, &nullTimeDest{&out.ExpiresAt}, &out.Note,
		d.TimeDest(&out.CreatedAt), &out.CreatedBy, &nullTimeDest{&out.EndedAt}, &out.EndReason,
		&out.DisplayName, &out.AccessMode, &out.Status, &home)
	out.HomeActive = home == 1
	return out, err
}

// GuestAdmit implements store.GuestStore.
func GuestAdmit(ctx context.Context, db DB, a store.GuestAdmission) (store.GuestRow, error) {
	if a.TenantID == "" || a.HomeTenant == "" || a.HomeSubject == "" || a.TenantID == a.HomeTenant {
		return store.GuestRow{}, errors.New("guest admit: two different tenants and a home subject are required")
	}
	if !store.ValidUserAccessMode(a.AccessMode) {
		return store.GuestRow{}, fmt.Errorf("guest admit: access_mode must be one of tenant|isolated, got %q", a.AccessMode)
	}
	if a.At.IsZero() {
		a.At = time.Now().UTC()
	}
	subject := store.GuestSubject(a.HomeTenant, a.HomeSubject)
	var out store.GuestRow
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		revived, err := guestMembershipWrite(ctx, tx, a, subject)
		if err != nil {
			return err
		}
		if err := guestUserWrite(ctx, tx, a, subject, revived); err != nil {
			return err
		}
		if a.Budget != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO token_limits
				(tenant_id, scope, scope_id, soft_limit, hard_limit, updated_at, updated_by) VALUES (?, 'user', ?, ?, ?, ?, ?)
				ON CONFLICT (tenant_id, scope, scope_id) DO NOTHING`,
				a.TenantID, subject, a.Budget.SoftLimit, a.Budget.HardLimit, d.TimeArg(a.At), a.Budget.UpdatedBy); err != nil {
				return fmt.Errorf("budget: %w", err)
			}
		}
		if err := guestGroups(ctx, tx, a.TenantID, subject, a.AddGroups, a.RemoveGroups, a.At, a.By); err != nil {
			return err
		}
		out, err = guestGet(ctx, tx, a.TenantID, subject)
		return err
	})
	if err != nil {
		return store.GuestRow{}, fmt.Errorf("guest admit: %w", err)
	}
	return out, nil
}

// guestMembershipWrite reuses an ended membership (revived) or inserts a new
// one. The home's created_at is copied by the statement itself, so it is the
// stored value whatever the engine's time precision.
func guestMembershipWrite(ctx context.Context, tx Querier, a store.GuestAdmission, subject string) (revived bool, err error) {
	d := tx.Dialect()
	const home = ` FROM users h WHERE h.tenant_id = ? AND h.subject = ? AND h.status = 'active' AND h.erased_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM guest_memberships x WHERE x.tenant_id = h.tenant_id AND x.subject = h.subject)`
	n, err := tx.Exec(ctx, `UPDATE guest_memberships SET home_created_at = (SELECT h.created_at`+home+`),
			expires_at = ?, note = ?, created_at = ?, created_by = ?, ended_at = NULL, end_reason = ''
		WHERE tenant_id = ? AND subject = ? AND ended_at IS NOT NULL AND EXISTS (SELECT 1`+home+`)`,
		a.HomeTenant, a.HomeSubject, nullTimeArg(d, a.ExpiresAt), a.Note, d.TimeArg(a.At), a.By,
		a.TenantID, subject, a.HomeTenant, a.HomeSubject)
	if err != nil {
		return false, fmt.Errorf("membership: %w", err)
	}
	if n > 0 {
		return true, nil
	}
	// Postgres cannot infer a placeholder's type in a SELECT list.
	at := "?"
	if d == Postgres {
		at = "CAST(? AS timestamptz)"
	}
	n, err = tx.Exec(ctx, `INSERT INTO guest_memberships
			(tenant_id, subject, expires_at, note, created_at, created_by, home_tenant, home_subject, home_created_at)
		SELECT CAST(? AS TEXT), CAST(? AS TEXT), `+at+`, CAST(? AS TEXT), `+at+`, CAST(? AS TEXT),
			h.tenant_id, h.subject, h.created_at`+home,
		a.TenantID, subject, nullTimeArg(d, a.ExpiresAt), a.Note, d.TimeArg(a.At), a.By, a.HomeTenant, a.HomeSubject)
	if IsUniqueViolation(err) {
		return false, &store.ErrConflict{Kind: "guest", ID: subject}
	}
	if err != nil {
		return false, fmt.Errorf("membership: %w", err)
	}
	if n == 0 {
		return false, store.ErrGuestHome
	}
	return false, nil
}

// guestUserWrite makes the guest's users row, or an ended guest's active
// again. With no earlier membership an existing row is a local user that
// happens to hold the subject, and is never taken over.
func guestUserWrite(ctx context.Context, tx Querier, a store.GuestAdmission, subject string, revived bool) error {
	d := tx.Dialect()
	const name = `(SELECT h.display_name FROM users h WHERE h.tenant_id = ? AND h.subject = ?)`
	if revived {
		n, err := tx.Exec(ctx, `UPDATE users SET status = 'active', access_mode = ?, display_name = `+name+`
			WHERE tenant_id = ? AND subject = ? AND erased_at IS NULL`,
			a.AccessMode, a.HomeTenant, a.HomeSubject, a.TenantID, subject)
		if err != nil {
			return fmt.Errorf("user: %w", err)
		}
		if n > 0 {
			// A removal still pending would go on to unbind, or erase, the
			// user just made active. One running such a stage right now is
			// waited out, as a re-enable waits (the admission rolls back).
			if _, err := tx.Exec(ctx, subjectRemovalRecord+` AND stage = ''`, a.TenantID, subject); err != nil {
				return fmt.Errorf("removal: %w", err)
			}
			var busy int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM auth_removals WHERE tenant_id = ? AND subject = ?`,
				a.TenantID, subject).Scan(&busy); err != nil {
				return fmt.Errorf("removal: %w", err)
			}
			if busy > 0 {
				return &store.ErrConflict{Kind: "removal", ID: subject}
			}
			return nil
		}
	}
	// The bootstrap marker and the row, as UserCreate writes them.
	if _, err := tx.Exec(ctx, `INSERT INTO tenant_bootstraps (tenant_id, at, via) VALUES (?, ?, 'users')
		ON CONFLICT (tenant_id) DO NOTHING`, a.TenantID, d.TimeArg(a.At)); err != nil {
		return fmt.Errorf("bootstrap marker: %w", err)
	}
	_, err := tx.Exec(ctx, `INSERT INTO users (tenant_id, subject, display_name, access_mode, status, created_at, created_by)
		VALUES (?, ?, `+name+`, ?, 'active', ?, ?)`,
		a.TenantID, subject, a.HomeTenant, a.HomeSubject, a.AccessMode, d.TimeArg(a.At), a.By)
	if IsUniqueViolation(err) {
		return &store.ErrConflict{Kind: "user", ID: subject}
	}
	if err != nil {
		return fmt.Errorf("user: %w", err)
	}
	return nil
}

// guestGroups applies a guest's group changes, bumping the tenant's version
// for each that changed something.
func guestGroups(ctx context.Context, tx Querier, tenantID, subject string, add, remove []string, at time.Time, by string) error {
	for _, g := range remove {
		n, err := tx.Exec(ctx, `DELETE FROM user_group_members WHERE tenant_id = ? AND group_name = ? AND member_kind = 'user' AND member_id = ?`,
			tenantID, g, subject)
		if err != nil {
			return fmt.Errorf("groups: %w", err)
		}
		if n > 0 {
			if err := bumpAclVersion(ctx, tx, tenantID); err != nil {
				return err
			}
		}
	}
	for _, g := range add {
		row := store.GroupMemberRow{TenantID: tenantID, GroupName: g, MemberKind: store.GroupMemberUser, MemberID: subject, AddedBy: by}
		if _, err := insertGroupMemberTx(ctx, tx, row, at); err != nil {
			return fmt.Errorf("groups: %w", err)
		}
	}
	return nil
}

// GuestUpdate implements store.GuestStore.
func GuestUpdate(ctx context.Context, db DB, tenantID, subject string, p store.GuestPatch) (store.GuestRow, error) {
	if p.At.IsZero() {
		p.At = time.Now().UTC()
	}
	var out store.GuestRow
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		set, args := "note = note", []any{}
		if p.Note != nil {
			set, args = "note = ?", append(args, *p.Note)
		}
		if p.ExpiresAt != nil {
			set, args = set+", expires_at = ?", append(args, nullTimeArg(d, *p.ExpiresAt))
		}
		// #nosec G202 -- set holds constant fragments; values are bound
		n, err := tx.Exec(ctx, `UPDATE guest_memberships SET `+set+` WHERE tenant_id = ? AND subject = ? AND ended_at IS NULL`,
			append(args, tenantID, subject)...)
		if err != nil {
			return err
		}
		if n == 0 {
			return &store.ErrNotFound{Kind: "guest", ID: subject}
		}
		if err := guestGroups(ctx, tx, tenantID, subject, p.AddGroups, p.RemoveGroups, p.At, p.By); err != nil {
			return err
		}
		out, err = guestGet(ctx, tx, tenantID, subject)
		return err
	})
	if err != nil {
		return store.GuestRow{}, fmt.Errorf("guest update: %w", err)
	}
	return out, nil
}

// GuestEnd implements store.GuestStore.
func GuestEnd(ctx context.Context, db DB, tenantID, subject, reason string, at time.Time) (bool, error) {
	var ended bool
	err := db.InTx(ctx, func(tx Querier) error {
		n, err := tx.Exec(ctx, `UPDATE guest_memberships SET ended_at = ?, end_reason = ?
			WHERE tenant_id = ? AND subject = ? AND ended_at IS NULL`, tx.Dialect().TimeArg(at), reason, tenantID, subject)
		if err != nil {
			return err
		}
		ended = n > 0
		// Only a guest's row: the subject alone does not say it is one.
		_, err = tx.Exec(ctx, `UPDATE users SET status = 'disabled' WHERE tenant_id = ? AND subject = ?
			AND EXISTS (SELECT 1 FROM guest_memberships g WHERE g.tenant_id = users.tenant_id AND g.subject = users.subject)`,
			tenantID, subject)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("guest end: %w", err)
	}
	return ended, nil
}

func guestGet(ctx context.Context, q Querier, tenantID, subject string) (store.GuestRow, error) {
	out, err := scanGuest(q.Dialect(), q.QueryRow(ctx, guestSelect+` WHERE g.tenant_id = ? AND g.subject = ?`, tenantID, subject))
	if err != nil {
		return store.GuestRow{}, NotFound(err, "guest", subject)
	}
	return out, nil
}

// GuestGet implements store.GuestStore.
func GuestGet(ctx context.Context, db DB, tenantID, subject string) (store.GuestRow, error) {
	return guestGet(ctx, db, tenantID, subject)
}

func guestQuery(ctx context.Context, db DB, where string, args ...any) ([]store.GuestRow, error) {
	rows, err := db.Query(ctx, guestSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.GuestRow{}
	for rows.Next() {
		r, err := scanGuest(db.Dialect(), rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GuestList implements store.GuestStore.
func GuestList(ctx context.Context, db DB, tenantID string) ([]store.GuestRow, error) {
	return guestQuery(ctx, db, ` WHERE g.tenant_id = ? AND g.ended_at IS NULL ORDER BY g.subject`, tenantID)
}

// GuestListByHome implements store.GuestStore.
func GuestListByHome(ctx context.Context, db DB, homeTenant, homeSubject string) ([]store.GuestRow, error) {
	return guestQuery(ctx, db, ` WHERE g.home_tenant = ? AND g.home_subject = ? AND g.ended_at IS NULL ORDER BY g.tenant_id`,
		homeTenant, homeSubject)
}

// GuestListDue implements store.GuestStore.
func GuestListDue(ctx context.Context, db DB, now time.Time, limit int) ([]store.GuestRow, error) {
	// The users tests are spelled as a CASE: with no row at all they are NULL,
	// and NOT NULL would drop the membership from the list.
	return guestQuery(ctx, db, ` WHERE g.ended_at IS NULL
		AND (g.expires_at <= ? OR CASE WHEN u.status = 'active' AND `+homeActive+` THEN 0 ELSE 1 END = 1)
		ORDER BY g.tenant_id, g.subject LIMIT ?`, db.Dialect().TimeArg(now), limit)
}
