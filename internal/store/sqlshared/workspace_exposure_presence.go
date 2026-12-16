package sqlshared

import (
	"context"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// WorkspaceExposurePresence* implements the presence half of
// store.WorkspaceExposureStore (RFC IH §6.8) for both stores: one row per
// open page (stream) and one per person (stream ""), upserted, so a
// surface keeps at most its open pages plus one row per person who came.

// WorkspaceExposurePresenceNote records that subject has page stream of the
// tenant's live exposure open at at, and removes this surface's page rows
// last refreshed before staleBefore (a replica that died with the page
// open never removed its own) and its people's last_seen rows (stream "")
// older than forgetBefore, so last_seen is kept for no longer than it is
// shown. A closed or unknown exposure writes nothing.
func WorkspaceExposurePresenceNote(ctx context.Context, q Querier, tenantID, exposureID, subject, stream, role string, at, staleBefore, forgetBefore time.Time) error {
	if subject == "" || stream == "" {
		return fmt.Errorf("workspace exposure presence note: subject and stream are required")
	}
	d := q.Dialect()
	if _, err := q.Exec(ctx, `DELETE FROM workspace_exposure_presence WHERE tenant_id = ? AND exposure_id = ?
		AND ((stream <> '' AND seen_at < ?) OR (stream = '' AND seen_at < ?))`,
		tenantID, exposureID, d.TimeArg(staleBefore.UTC()), d.TimeArg(forgetBefore.UTC())); err != nil {
		return fmt.Errorf("workspace exposure presence note: %w", err)
	}
	return upsertPresence(ctx, q, tenantID, exposureID, subject, stream, role, at)
}

// WorkspaceExposurePresenceLeave removes page stream of subject and records
// at as the person's last_seen (their stream "" row).
func WorkspaceExposurePresenceLeave(ctx context.Context, q Querier, tenantID, exposureID, subject, stream, role string, at time.Time) error {
	if subject == "" || stream == "" {
		return fmt.Errorf("workspace exposure presence leave: subject and stream are required")
	}
	if _, err := q.Exec(ctx, `DELETE FROM workspace_exposure_presence WHERE tenant_id = ? AND exposure_id = ? AND subject = ? AND stream = ?`,
		tenantID, exposureID, subject, stream); err != nil {
		return fmt.Errorf("workspace exposure presence leave: %w", err)
	}
	return upsertPresence(ctx, q, tenantID, exposureID, subject, "", role, at)
}

// WorkspaceExposurePresenceDrop removes page stream of subject and writes
// nothing else: a page that ended because the person was refused (their
// membership or account gone, perhaps erased) leaves no last_seen behind.
func WorkspaceExposurePresenceDrop(ctx context.Context, q Querier, tenantID, exposureID, subject, stream string) error {
	if _, err := q.Exec(ctx, `DELETE FROM workspace_exposure_presence WHERE tenant_id = ? AND exposure_id = ? AND subject = ? AND stream = ?`,
		tenantID, exposureID, subject, stream); err != nil {
		return fmt.Errorf("workspace exposure presence drop: %w", err)
	}
	return nil
}

// upsertPresence writes one row, only while the exposure is live.
func upsertPresence(ctx context.Context, q Querier, tenantID, exposureID, subject, stream, role string, at time.Time) error {
	d := q.Dialect()
	_, err := q.Exec(ctx, `INSERT INTO workspace_exposure_presence (tenant_id, exposure_id, subject, stream, role, seen_at)
		SELECT ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM workspace_exposures WHERE tenant_id = ? AND id = ? AND `+exposureLive+`)
		ON CONFLICT (tenant_id, exposure_id, subject, stream) DO UPDATE SET role = excluded.role, seen_at = excluded.seen_at`,
		tenantID, exposureID, subject, stream, role, d.TimeArg(at.UTC()), tenantID, exposureID)
	if err != nil {
		return fmt.Errorf("workspace exposure presence: %w", err)
	}
	return nil
}

// WorkspaceExposurePresenceList returns the tenant's exposure's rows seen at
// or after since, ordered by subject then stream.
func WorkspaceExposurePresenceList(ctx context.Context, q Querier, tenantID, exposureID string, since time.Time) ([]store.WorkspaceExposurePresence, error) {
	d := q.Dialect()
	rows, err := q.Query(ctx, `SELECT subject, stream, role, seen_at FROM workspace_exposure_presence
		WHERE tenant_id = ? AND exposure_id = ? AND seen_at >= ? ORDER BY subject, stream`, tenantID, exposureID, d.TimeArg(since.UTC()))
	if err != nil {
		return nil, fmt.Errorf("workspace exposure presence list: %w", err)
	}
	defer rows.Close()
	out := []store.WorkspaceExposurePresence{}
	for rows.Next() {
		var p store.WorkspaceExposurePresence
		if err := rows.Scan(&p.Subject, &p.Stream, &p.Role, d.TimeDest(&p.SeenAt)); err != nil {
			return nil, fmt.Errorf("workspace exposure presence list: %w", err)
		}
		p.SeenAt = p.SeenAt.UTC()
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("workspace exposure presence list: %w", err)
	}
	return out, nil
}

// WorkspaceExposurePresenceCountSubject counts subject's presence rows on
// every surface of the tenant: an erasure's preview.
func WorkspaceExposurePresenceCountSubject(ctx context.Context, q Querier, tenantID, subject string) (int, error) {
	var n int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM workspace_exposure_presence WHERE tenant_id = ? AND subject = ?`, tenantID, subject).Scan(&n); err != nil {
		return 0, fmt.Errorf("workspace exposure presence count: %w", err)
	}
	return n, nil
}

// WorkspaceExposurePresenceDeleteSubject removes subject's presence rows on
// every surface of the tenant and returns how many: an erasure's.
func WorkspaceExposurePresenceDeleteSubject(ctx context.Context, q Querier, tenantID, subject string) (int, error) {
	n, err := q.Exec(ctx, `DELETE FROM workspace_exposure_presence WHERE tenant_id = ? AND subject = ?`, tenantID, subject)
	if err != nil {
		return 0, fmt.Errorf("workspace exposure presence delete: %w", err)
	}
	return int(n), nil
}
