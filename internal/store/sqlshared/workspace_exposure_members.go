package sqlshared

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// WorkspaceExposureMember* implements store.WorkspaceExposureMemberStore
// (RFC IH §8) for both stores. See internal/store/workspace_exposure_members.go
// for the contract.

const exposureMemberCols = "tenant_id, exposure_id, kind, member_id, role, granted_by_kind, granted_by, created_at, expires_at"

func scanExposureMember(d Dialect, sc Row) (store.WorkspaceExposureMember, error) {
	var m store.WorkspaceExposureMember
	var expires time.Time
	if err := sc.Scan(&m.TenantID, &m.ExposureID, &m.Kind, &m.MemberID, &m.Role, &m.GrantedByKind, &m.GrantedBy,
		d.TimeDest(&m.CreatedAt), &nullTimeDest{&expires}); err != nil {
		return store.WorkspaceExposureMember{}, err
	}
	m.CreatedAt = m.CreatedAt.UTC()
	if !expires.IsZero() {
		v := expires.UTC()
		m.ExpiresAt = &v
	}
	return m, nil
}

func collectExposureMembers(d Dialect, rows Rows) ([]store.WorkspaceExposureMember, error) {
	defer rows.Close()
	out := []store.WorkspaceExposureMember{}
	for rows.Next() {
		m, err := scanExposureMember(d, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// WorkspaceExposureMemberList reads the entries of a live exposure: the
// join keeps a closed one's (the close deletes them, but a store that ever
// kept one must not let it open the page).
func WorkspaceExposureMemberList(ctx context.Context, q Querier, tenantID, exposureID string) ([]store.WorkspaceExposureMember, error) {
	rows, err := q.Query(ctx, `SELECT m.tenant_id, m.exposure_id, m.kind, m.member_id, m.role, m.granted_by_kind, m.granted_by, m.created_at, m.expires_at
		FROM workspace_exposure_members m JOIN workspace_exposures e ON e.tenant_id = m.tenant_id AND e.id = m.exposure_id
		WHERE m.tenant_id = ? AND m.exposure_id = ? AND e.closed_at IS NULL ORDER BY m.kind, m.member_id`, tenantID, exposureID)
	if err != nil {
		return nil, fmt.Errorf("workspace exposure member list: %w", err)
	}
	return collectExposureMembers(q.Dialect(), rows)
}

// WorkspaceExposureMemberPutWith writes a surface's entries in one
// transaction of the backend's own (SQLite's must be immediate: the count is
// read before the write, see WorkspaceExposureCreateWith).
func WorkspaceExposureMemberPutWith(ctx context.Context, tenantID, exposureID string, rows []store.WorkspaceExposureMember, replace bool, max int, withFeeds bool, inTx func(func(Querier) error) error) error {
	for _, m := range rows {
		if m.Kind == "" || m.MemberID == "" || m.Role == "" {
			return fmt.Errorf("workspace exposure member put: kind, member_id and role are required")
		}
	}
	err := inTx(func(tx Querier) error {
		// The exposure's row first (RFC IH D11): marked shared, by a write
		// that matches only a live row with no feeds or a share that opted
		// in. It takes the row's lock before anything else, so a feeds
		// write racing it waits and then sees the mark
		// (WorkspaceExposureSetFeeds). The opt-in is this share's, never an
		// earlier one's: a share without it clears it, which is safe since
		// the row then holds no feeds (the write matched only so).
		n, err := tx.Exec(ctx, `UPDATE workspace_exposures SET shared = ?, shared_with_feeds = ?
			WHERE tenant_id = ? AND id = ? AND `+exposureLive+` AND (fluid_feeds IS NULL OR ?)`,
			true, withFeeds, tenantID, exposureID, withFeeds)
		if err != nil {
			return err
		}
		if n == 0 {
			var live int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM workspace_exposures WHERE tenant_id = ? AND id = ? AND `+exposureLive,
				tenantID, exposureID).Scan(&live); err != nil {
				return err
			}
			if live == 0 {
				return &store.ErrNotFound{Kind: "workspace_exposure", ID: exposureID}
			}
			return &store.ErrFeedsShared{ID: exposureID}
		}
		if replace {
			if _, err := tx.Exec(ctx, `DELETE FROM workspace_exposure_members WHERE tenant_id = ? AND exposure_id = ?`, tenantID, exposureID); err != nil {
				return err
			}
		}
		d := tx.Dialect()
		now := time.Now().UTC()
		for _, m := range rows {
			var expires any
			if m.ExpiresAt != nil {
				expires = d.TimeArg(m.ExpiresAt.UTC())
			}
			if _, err := tx.Exec(ctx, `INSERT INTO workspace_exposure_members (`+exposureMemberCols+`) VALUES (`+Placeholders(9)+`)
				ON CONFLICT (tenant_id, exposure_id, kind, member_id) DO UPDATE SET role = excluded.role,
				granted_by_kind = excluded.granted_by_kind, granted_by = excluded.granted_by, expires_at = excluded.expires_at`,
				tenantID, exposureID, m.Kind, m.MemberID, m.Role, m.GrantedByKind, m.GrantedBy, d.TimeArg(now), expires); err != nil {
				return err
			}
		}
		count, err := markShared(ctx, tx, tenantID, exposureID)
		if err != nil {
			return err
		}
		if max > 0 && count > max {
			// Returning the error rolls the writes back.
			return &store.ErrExposureMemberLimit{Max: max}
		}
		return nil
	})
	var nf *store.ErrNotFound
	var lim *store.ErrExposureMemberLimit
	var fs *store.ErrFeedsShared
	if err == nil || errors.As(err, &nf) || errors.As(err, &lim) || errors.As(err, &fs) {
		return err
	}
	return fmt.Errorf("workspace exposure member put: %w", err)
}

// markShared counts the exposure's entries and sets its shared mark to
// match: a surface left with none is no longer shared, and its share's
// opt-in to feeds goes with the last entry. Called inside a transaction
// that already holds the exposure's row.
func markShared(ctx context.Context, tx Querier, tenantID, exposureID string) (int, error) {
	var n int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM workspace_exposure_members WHERE tenant_id = ? AND exposure_id = ?`,
		tenantID, exposureID).Scan(&n); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE workspace_exposures SET shared = ?, shared_with_feeds = (shared_with_feeds AND ?) WHERE tenant_id = ? AND id = ?`,
		n > 0, n > 0, tenantID, exposureID); err != nil {
		return 0, err
	}
	return n, nil
}

// WorkspaceExposureMemberDelete removes entries and returns them, read and
// deleted in one transaction.
func WorkspaceExposureMemberDeleteWith(ctx context.Context, tenantID, exposureID string, keys []store.WorkspaceExposureMemberKey, inTx func(func(Querier) error) error) ([]store.WorkspaceExposureMember, error) {
	var out []store.WorkspaceExposureMember
	err := inTx(func(tx Querier) error {
		cond, args := `tenant_id = ? AND exposure_id = ?`, []any{tenantID, exposureID}
		if keys != nil {
			if len(keys) == 0 {
				out = []store.WorkspaceExposureMember{}
				return nil
			}
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, `(kind = ? AND member_id = ?)`)
				args = append(args, k.Kind, k.MemberID)
			}
			cond += ` AND (` + strings.Join(parts, ` OR `) + `)`
		}
		// The exposure's row is taken first, as a put takes it, so the
		// count below sees every put that committed before it.
		if _, err := tx.Exec(ctx, `UPDATE workspace_exposures SET shared = shared WHERE tenant_id = ? AND id = ?`, tenantID, exposureID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+exposureMemberCols+` FROM workspace_exposure_members WHERE `+cond+` ORDER BY kind, member_id`, args...)
		if err != nil {
			return err
		}
		if out, err = collectExposureMembers(tx.Dialect(), rows); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `DELETE FROM workspace_exposure_members WHERE `+cond, args...); err != nil {
			return err
		}
		_, err = markShared(ctx, tx, tenantID, exposureID)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("workspace exposure member delete: %w", err)
	}
	return out, nil
}

// WorkspaceExposureMembershipsOf reads, by the member index, the entries
// naming subject or one of groups on live exposures.
func WorkspaceExposureMembershipsOf(ctx context.Context, q Querier, tenantID, subject string, groups []string) ([]store.WorkspaceExposureMember, error) {
	cond, args := `(m.kind = ? AND m.member_id = ?)`, []any{tenantID, store.WorkspaceMemberUser, subject}
	if len(groups) > 0 {
		cond = `(` + cond + ` OR (m.kind = ? AND m.member_id IN (` + Placeholders(len(groups)) + `)))`
		args = append(args, store.WorkspaceMemberGroup)
		for _, g := range groups {
			args = append(args, g)
		}
	}
	rows, err := q.Query(ctx, `SELECT m.tenant_id, m.exposure_id, m.kind, m.member_id, m.role, m.granted_by_kind, m.granted_by, m.created_at, m.expires_at
		FROM workspace_exposure_members m JOIN workspace_exposures e ON e.tenant_id = m.tenant_id AND e.id = m.exposure_id
		WHERE m.tenant_id = ? AND `+cond+` AND e.closed_at IS NULL ORDER BY m.exposure_id, m.kind, m.member_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("workspace exposure memberships: %w", err)
	}
	return collectExposureMembers(q.Dialect(), rows)
}

// WorkspaceExposureMemberPurgeExpired reads and deletes the expired entries
// in one transaction.
func WorkspaceExposureMemberPurgeExpiredWith(ctx context.Context, at time.Time, inTx func(func(Querier) error) error) ([]store.WorkspaceExposureMember, error) {
	var out []store.WorkspaceExposureMember
	err := inTx(func(tx Querier) error {
		ts := tx.Dialect().TimeArg(at.UTC())
		rows, err := tx.Query(ctx, `SELECT `+exposureMemberCols+` FROM workspace_exposure_members WHERE expires_at IS NOT NULL AND expires_at <= ? ORDER BY tenant_id, exposure_id, kind, member_id`, ts)
		if err != nil {
			return err
		}
		if out, err = collectExposureMembers(tx.Dialect(), rows); err != nil {
			return err
		}
		// Each surface the purge touches has its shared mark recomputed
		// (RFC IH D11), as a delete's is: its row taken first, in the
		// order the rows were read (tenant, then exposure), so two purges
		// take them in one order, then its expired entries removed.
		type surface struct{ tenant, id string }
		var touched []surface
		for _, m := range out {
			if n := len(touched); n == 0 || touched[n-1] != (surface{m.TenantID, m.ExposureID}) {
				touched = append(touched, surface{m.TenantID, m.ExposureID})
			}
		}
		for _, sf := range touched {
			if _, err := tx.Exec(ctx, `UPDATE workspace_exposures SET shared = shared WHERE tenant_id = ? AND id = ?`, sf.tenant, sf.id); err != nil {
				return err
			}
		}
		for _, sf := range touched {
			if _, err := tx.Exec(ctx, `DELETE FROM workspace_exposure_members WHERE tenant_id = ? AND exposure_id = ? AND expires_at IS NOT NULL AND expires_at <= ?`,
				sf.tenant, sf.id, ts); err != nil {
				return err
			}
			if _, err := markShared(ctx, tx, sf.tenant, sf.id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("workspace exposure member purge: %w", err)
	}
	return out, nil
}

// WorkspaceExposureExtendViewerLease is WorkspaceExposureExtendLease on the
// viewers' own column.
func WorkspaceExposureExtendViewerLease(ctx context.Context, db DB, tenantID, id string, until time.Time) (time.Time, error) {
	var end time.Time
	err := db.InTx(ctx, func(tx Querier) error {
		at := tx.Dialect().TimeArg(until.UTC())
		if _, err := tx.Exec(ctx, `UPDATE workspace_exposures SET viewer_lease_expires_at = ? WHERE tenant_id = ? AND id = ? AND `+exposureLive+
			` AND (viewer_lease_expires_at IS NULL OR viewer_lease_expires_at < ?)`, at, tenantID, id, at); err != nil {
			return fmt.Errorf("workspace exposure viewer lease: %w", err)
		}
		e, err := WorkspaceExposureGet(ctx, tx, tenantID, id)
		if err != nil {
			return err
		}
		if !e.Live() || e.ViewerLeaseExpiresAt == nil {
			return &store.ErrNotFound{Kind: "workspace_exposure", ID: id}
		}
		end = *e.ViewerLeaseExpiresAt
		return nil
	})
	if err != nil {
		return time.Time{}, err
	}
	return end, nil
}

// deleteExposureMembersOf removes the entries of a workspace's exposures,
// in the transaction that closes them.
func deleteExposureMembersOf(ctx context.Context, tx Querier, tenantID, workspaceID string) error {
	_, err := tx.Exec(ctx, `DELETE FROM workspace_exposure_members WHERE tenant_id = ? AND exposure_id IN
		(SELECT id FROM workspace_exposures WHERE tenant_id = ? AND workspace_id = ?)`, tenantID, tenantID, workspaceID)
	return err
}
