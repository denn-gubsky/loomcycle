package sqlshared

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// WorkspaceExposure* implements store.WorkspaceExposureStore (RFC GW P9) for
// both stores. See internal/store/workspace_exposures.go for the contract.

const (
	exposureInsertCols = "id, tenant_id, user_id, workspace_id, port, title, kind, created_at, last_used_at, workspace_name, run_id, idle_timeout_s"
	exposureCols       = exposureInsertCols + ", lease_expires_at, closed_at, closed_reason, fluid_tree, fluid_data, fluid_feeds, feed_lease_holder, feed_lease_expires_at, fluid_design, viewer_lease_expires_at, shared, shared_with_feeds, persist, owner_state, parked_at, presence_events"
	// exposureLive selects the rows that serve a page (RFC HI D6).
	exposureLive = "closed_at IS NULL"
)

func scanExposure(d Dialect, sc Row) (store.WorkspaceExposure, error) {
	var e store.WorkspaceExposure
	var idle sql.NullInt64
	var lease, closed, feedLease, viewerLease, parked time.Time
	var feedHolder sql.NullString
	if err := sc.Scan(&e.ID, &e.TenantID, &e.UserID, &e.WorkspaceID, &e.Port, &e.Title, &e.Kind,
		d.TimeDest(&e.CreatedAt), d.TimeDest(&e.LastUsedAt), &e.WorkspaceName, &e.RunID, &idle,
		&nullTimeDest{&lease}, &nullTimeDest{&closed}, &e.ClosedReason, &e.FluidTree, &e.FluidData,
		&e.FluidFeeds, &feedHolder, &nullTimeDest{&feedLease}, &e.FluidDesign, &nullTimeDest{&viewerLease}, &e.Shared, &e.SharedWithFeeds,
		&e.Persist, &e.OwnerState, &nullTimeDest{&parked}, &e.PresenceEvents); err != nil {
		return store.WorkspaceExposure{}, err
	}
	if !viewerLease.IsZero() {
		v := viewerLease.UTC()
		e.ViewerLeaseExpiresAt = &v
	}
	if !parked.IsZero() {
		v := parked.UTC()
		e.ParkedAt = &v
	}
	e.CreatedAt, e.LastUsedAt = e.CreatedAt.UTC(), e.LastUsedAt.UTC()
	if idle.Valid {
		v := int(idle.Int64)
		e.IdleTimeoutS = &v
	}
	if !lease.IsZero() {
		v := lease.UTC()
		e.LeaseExpiresAt = &v
	}
	if !closed.IsZero() {
		v := closed.UTC()
		e.ClosedAt = &v
	}
	e.FeedLeaseHolder = feedHolder.String
	if !feedLease.IsZero() {
		v := feedLease.UTC()
		e.FeedLeaseExpiresAt = &v
	}
	return e, nil
}

func collectExposures(d Dialect, rows Rows) ([]store.WorkspaceExposure, error) {
	defer rows.Close()
	out := []store.WorkspaceExposure{}
	for rows.Next() {
		e, err := scanExposure(d, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// WorkspaceExposureCreate counts the live rows and inserts in one
// transaction. Under Postgres' read-committed two creates racing on one
// workspace can both see max-1 and pass: the bound is a resource limit, and
// one over it for a moment is harmless; the unique (workspace_id, port) index
// over live rows is exact.
func WorkspaceExposureCreate(ctx context.Context, db DB, e store.WorkspaceExposure, max int) (store.WorkspaceExposure, error) {
	return WorkspaceExposureCreateWith(ctx, db, e, max, func(fn func(Querier) error) error { return db.InTx(ctx, fn) })
}

// WorkspaceExposureCreateWith is WorkspaceExposureCreate with the backend's
// own transaction. The count and the insert must be one write: SQLite runs
// them under BEGIN IMMEDIATE, because a deferred transaction's count takes a
// read snapshot that cannot become a write once another write commits, and
// SQLite then answers SQLITE_BUSY at once instead of waiting.
func WorkspaceExposureCreateWith(ctx context.Context, q Querier, e store.WorkspaceExposure, max int, inTx func(func(Querier) error) error) (store.WorkspaceExposure, error) {
	if e.ID == "" || e.WorkspaceID == "" || e.Port < 1 || e.Port > 65535 {
		return store.WorkspaceExposure{}, fmt.Errorf("workspace exposure create: id, workspace_id and a port are required")
	}
	if e.Kind != store.WorkspaceExposurePage && e.Kind != store.WorkspaceExposurePanel {
		return store.WorkspaceExposure{}, fmt.Errorf("workspace exposure create: unknown kind %q", e.Kind)
	}
	err := inTx(func(tx Querier) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM workspace_exposures WHERE tenant_id = ? AND workspace_id = ? AND `+exposureLive,
			e.TenantID, e.WorkspaceID).Scan(&n); err != nil {
			return fmt.Errorf("workspace exposure count: %w", err)
		}
		if max > 0 && n >= max {
			return &store.ErrExposureLimit{Max: max}
		}
		d := tx.Dialect()
		now := time.Now().UTC()
		var idle any
		if e.IdleTimeoutS != nil {
			idle = *e.IdleTimeoutS
		}
		_, err := tx.Exec(ctx, `INSERT INTO workspace_exposures (`+exposureInsertCols+`) VALUES (`+Placeholders(12)+`)`,
			e.ID, e.TenantID, e.UserID, e.WorkspaceID, e.Port, e.Title, e.Kind, d.TimeArg(now), d.TimeArg(now),
			e.WorkspaceName, e.RunID, idle)
		if IsUniqueViolation(err) {
			return &store.ErrConflict{Kind: "workspace_exposure", ID: fmt.Sprint(e.Port)}
		}
		return err
	})
	var lim *store.ErrExposureLimit
	var conflict *store.ErrConflict
	if errors.As(err, &lim) || errors.As(err, &conflict) {
		return store.WorkspaceExposure{}, err
	}
	if err != nil {
		return store.WorkspaceExposure{}, fmt.Errorf("workspace exposure create: %w", err)
	}
	return WorkspaceExposureGet(ctx, q, e.TenantID, e.ID)
}

func WorkspaceExposureGet(ctx context.Context, q Querier, tenantID, id string) (store.WorkspaceExposure, error) {
	e, err := scanExposure(q.Dialect(), q.QueryRow(ctx,
		`SELECT `+exposureCols+` FROM workspace_exposures WHERE tenant_id = ? AND id = ?`, tenantID, id))
	if err != nil {
		return store.WorkspaceExposure{}, NotFound(err, "workspace_exposure", id)
	}
	return e, nil
}

func WorkspaceExposureListByWorkspace(ctx context.Context, q Querier, tenantID, workspaceID string) ([]store.WorkspaceExposure, error) {
	rows, err := q.Query(ctx, `SELECT `+exposureCols+` FROM workspace_exposures WHERE tenant_id = ? AND workspace_id = ? AND `+exposureLive+` ORDER BY created_at, id`,
		tenantID, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("workspace exposure list: %w", err)
	}
	return collectExposures(q.Dialect(), rows)
}

func WorkspaceExposureListByUser(ctx context.Context, q Querier, tenantID, userID string) ([]store.WorkspaceExposure, error) {
	rows, err := q.Query(ctx, `SELECT `+exposureCols+` FROM workspace_exposures WHERE tenant_id = ? AND user_id = ? AND `+exposureLive+` ORDER BY created_at, id`,
		tenantID, userID)
	if err != nil {
		return nil, fmt.Errorf("workspace exposure list by user: %w", err)
	}
	return collectExposures(q.Dialect(), rows)
}

// WorkspaceExposureClose marks a live row closed and drops its data model
// (RFC HR, Privacy), its feeds and its feed lease in the same write. Only a
// live row matches, so a second close keeps the first reason and reports
// false. Its member entries go in the same transaction (RFC IH D1): a
// closed surface lets no member in, and keeps no list of who was one; so do
// the assets a persistent surface copied at its park (RFC IH §6.13.5), and
// its media references (RFC IR).
func WorkspaceExposureClose(ctx context.Context, db DB, tenantID, id, reason string, at time.Time) (bool, error) {
	var n int64
	err := db.InTx(ctx, func(tx Querier) error {
		var err error
		n, err = tx.Exec(ctx, `UPDATE workspace_exposures SET closed_at = ?, closed_reason = ?, fluid_data = NULL, fluid_feeds = NULL, feed_lease_holder = NULL, feed_lease_expires_at = NULL WHERE tenant_id = ? AND id = ? AND `+exposureLive,
			tx.Dialect().TimeArg(at.UTC()), reason, tenantID, id)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `DELETE FROM workspace_exposure_members WHERE tenant_id = ? AND exposure_id = ?`, tenantID, id); err != nil {
			return err
		}
		// A closed surface shows no media (RFC IR §10): what it pinned is
		// left for the idle sweep to collect past the grace period.
		if err = SurfaceMediaDropRefs(ctx, tx, tenantID, id); err != nil {
			return err
		}
		return deleteExposureAssets(ctx, tx, tenantID, id)
	})
	if err != nil {
		return false, fmt.Errorf("workspace exposure close: %w", err)
	}
	return n > 0, nil
}

// WorkspaceExposureExtendLease writes the later of the stored and the asked
// end, on a live row only, and reads the row back in the same transaction.
func WorkspaceExposureExtendLease(ctx context.Context, db DB, tenantID, id string, until time.Time) (time.Time, error) {
	var end time.Time
	err := db.InTx(ctx, func(tx Querier) error {
		at := tx.Dialect().TimeArg(until.UTC())
		if _, err := tx.Exec(ctx, `UPDATE workspace_exposures SET lease_expires_at = ? WHERE tenant_id = ? AND id = ? AND `+exposureLive+
			` AND (lease_expires_at IS NULL OR lease_expires_at < ?)`, at, tenantID, id, at); err != nil {
			return fmt.Errorf("workspace exposure lease: %w", err)
		}
		e, err := WorkspaceExposureGet(ctx, tx, tenantID, id)
		if err != nil {
			return err
		}
		if !e.Live() || e.LeaseExpiresAt == nil {
			return &store.ErrNotFound{Kind: "workspace_exposure", ID: id}
		}
		end = *e.LeaseExpiresAt
		return nil
	})
	if err != nil {
		return time.Time{}, err
	}
	return end, nil
}

func WorkspaceExposureClearLease(ctx context.Context, q Querier, tenantID, id string) (bool, error) {
	n, err := q.Exec(ctx, `UPDATE workspace_exposures SET lease_expires_at = NULL WHERE tenant_id = ? AND id = ? AND `+exposureLive,
		tenantID, id)
	if err != nil {
		return false, fmt.Errorf("workspace exposure lease clear: %w", err)
	}
	return n > 0, nil
}

func WorkspaceExposurePurgeClosed(ctx context.Context, q Querier, before time.Time) (int64, error) {
	// A closed page's entries went with its close; any a store kept go with
	// the row.
	if _, err := q.Exec(ctx, `DELETE FROM workspace_exposure_members WHERE exposure_id IN (SELECT id FROM workspace_exposures WHERE closed_at < ?)`,
		q.Dialect().TimeArg(before.UTC())); err != nil {
		return 0, fmt.Errorf("workspace exposure purge: %w", err)
	}
	if _, err := q.Exec(ctx, `DELETE FROM workspace_exposure_assets WHERE exposure_id IN (SELECT id FROM workspace_exposures WHERE closed_at < ?)`,
		q.Dialect().TimeArg(before.UTC())); err != nil {
		return 0, fmt.Errorf("workspace exposure purge: %w", err)
	}
	if _, err := q.Exec(ctx, `DELETE FROM workspace_exposure_presence WHERE (tenant_id, exposure_id) IN (SELECT tenant_id, id FROM workspace_exposures WHERE closed_at < ?)`,
		q.Dialect().TimeArg(before.UTC())); err != nil {
		return 0, fmt.Errorf("workspace exposure purge: %w", err)
	}
	n, err := q.Exec(ctx, `DELETE FROM workspace_exposures WHERE closed_at < ?`, q.Dialect().TimeArg(before.UTC()))
	if err != nil {
		return 0, fmt.Errorf("workspace exposure purge: %w", err)
	}
	return n, nil
}

func WorkspaceExposureTouch(ctx context.Context, q Querier, tenantID, id string, at time.Time) error {
	if _, err := q.Exec(ctx, `UPDATE workspace_exposures SET last_used_at = ? WHERE tenant_id = ? AND id = ? AND `+exposureLive,
		q.Dialect().TimeArg(at.UTC()), tenantID, id); err != nil {
		return fmt.Errorf("workspace exposure touch: %w", err)
	}
	return nil
}

func WorkspaceExposureListIdle(ctx context.Context, q Querier, before time.Time) ([]store.WorkspaceExposure, error) {
	rows, err := q.Query(ctx, `SELECT `+exposureCols+` FROM workspace_exposures WHERE last_used_at < ? AND `+exposureLive+` ORDER BY last_used_at, id`,
		q.Dialect().TimeArg(before.UTC()))
	if err != nil {
		return nil, fmt.Errorf("workspace exposure list idle: %w", err)
	}
	return collectExposures(q.Dialect(), rows)
}

// WorkspaceExposureSetTree is a compare-and-set on the live row's
// fluid_tree: the update matches only while the stored text is still from.
func WorkspaceExposureSetTree(ctx context.Context, q Querier, tenantID, id string, from, to *string) (bool, error) {
	query := `UPDATE workspace_exposures SET fluid_tree = ? WHERE tenant_id = ? AND id = ? AND ` + exposureLive + ` AND `
	args := []any{to, tenantID, id}
	if from == nil {
		query += `fluid_tree IS NULL`
	} else {
		query += `fluid_tree = ?`
		args = append(args, *from)
	}
	n, err := q.Exec(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("workspace exposure set tree: %w", err)
	}
	return n > 0, nil
}

// WorkspaceExposureSetData is a compare-and-set on the live row's
// fluid_data, as WorkspaceExposureSetTree is on fluid_tree: the update
// matches only while the stored text is still from, and writes no other
// column.
func WorkspaceExposureSetData(ctx context.Context, q Querier, tenantID, id string, from, to *string) (bool, error) {
	query := `UPDATE workspace_exposures SET fluid_data = ? WHERE tenant_id = ? AND id = ? AND ` + exposureLive + ` AND `
	args := []any{to, tenantID, id}
	if from == nil {
		query += `fluid_data IS NULL`
	} else {
		query += `fluid_data = ?`
		args = append(args, *from)
	}
	n, err := q.Exec(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("workspace exposure set data: %w", err)
	}
	return n > 0, nil
}

// WorkspaceExposureSetDesign is a compare-and-set on the live row's
// fluid_design, as WorkspaceExposureSetData is on fluid_data, and writes no
// other column.
func WorkspaceExposureSetDesign(ctx context.Context, q Querier, tenantID, id string, from, to *string) (bool, error) {
	cond, args := textIs("fluid_design", from, []any{to, tenantID, id})
	n, err := q.Exec(ctx, `UPDATE workspace_exposures SET fluid_design = ? WHERE tenant_id = ? AND id = ? AND `+exposureLive+` AND `+cond, args...)
	if err != nil {
		return false, fmt.Errorf("workspace exposure set design: %w", err)
	}
	return n > 0, nil
}

// textIs is the compare half of a compare-and-set on a nullable text
// column: col IS NULL for a nil from, col = from otherwise.
func textIs(col string, from *string, args []any) (string, []any) {
	if from == nil {
		return col + ` IS NULL`, args
	}
	return col + ` = ?`, append(args, *from)
}

// WorkspaceExposureSetFeeds is a compare-and-set on the live row's
// fluid_feeds, as WorkspaceExposureSetData is on fluid_data, and writes no
// other column. Feeds on a shared surface need its share's opt-in (RFC IH
// D11): the condition is on the row the member write marks, in the same
// statement, so the two writes are serialised on the row and neither side
// can slip past the other.
func WorkspaceExposureSetFeeds(ctx context.Context, q Querier, tenantID, id string, from, to *string) (bool, error) {
	cond, args := textIs("fluid_feeds", from, []any{to, tenantID, id})
	if to != nil {
		cond += ` AND (NOT shared OR shared_with_feeds)`
	}
	n, err := q.Exec(ctx, `UPDATE workspace_exposures SET fluid_feeds = ? WHERE tenant_id = ? AND id = ? AND `+exposureLive+` AND `+cond, args...)
	if err != nil {
		return false, fmt.Errorf("workspace exposure set feeds: %w", err)
	}
	if n == 0 && to != nil {
		var shared, withFeeds bool
		err := q.QueryRow(ctx, `SELECT shared, shared_with_feeds FROM workspace_exposures WHERE tenant_id = ? AND id = ? AND `+exposureLive,
			tenantID, id).Scan(&shared, &withFeeds)
		if err == nil && shared && !withFeeds {
			return false, &store.ErrFeedsShared{ID: id}
		}
	}
	return n > 0, nil
}

// WorkspaceExposureSetFeedWrite sets fluid_data and fluid_feeds in one
// update that matches only while both still hold their from values.
func WorkspaceExposureSetFeedWrite(ctx context.Context, q Querier, tenantID, id string, dataFrom, dataTo, feedsFrom, feedsTo *string) (bool, error) {
	dataCond, args := textIs("fluid_data", dataFrom, []any{dataTo, feedsTo, tenantID, id})
	feedsCond, args := textIs("fluid_feeds", feedsFrom, args)
	n, err := q.Exec(ctx, `UPDATE workspace_exposures SET fluid_data = ?, fluid_feeds = ? WHERE tenant_id = ? AND id = ? AND `+exposureLive+
		` AND `+dataCond+` AND `+feedsCond, args...)
	if err != nil {
		return false, fmt.Errorf("workspace exposure set feed write: %w", err)
	}
	return n > 0, nil
}

// WorkspaceExposureClaimFeeds takes or renews the feed lease in one
// conditional update: the row matches when it is live, held by a run (a
// parked surface's feeds never run, RFC IH D30), has feeds, and its
// lease is free or already holder's, so two replicas racing for a free
// lease cannot both match (the second sees the first's unexpired holder).
// A renewal that writes an unchanged value still counts as a matched row
// on both backends.
func WorkspaceExposureClaimFeeds(ctx context.Context, q Querier, tenantID, id, holder string, now, until time.Time) (bool, error) {
	if holder == "" {
		return false, nil
	}
	d := q.Dialect()
	n, err := q.Exec(ctx, `UPDATE workspace_exposures SET feed_lease_holder = ?, feed_lease_expires_at = ?
		WHERE tenant_id = ? AND id = ? AND `+exposureLive+` AND fluid_feeds IS NOT NULL AND owner_state = ?
		AND (feed_lease_holder IS NULL OR feed_lease_holder = '' OR feed_lease_expires_at IS NULL
			OR feed_lease_expires_at <= ? OR feed_lease_holder = ?)`,
		holder, d.TimeArg(until.UTC()), tenantID, id, store.WorkspaceExposureOwnerRun, d.TimeArg(now.UTC()), holder)
	if err != nil {
		return false, fmt.Errorf("workspace exposure claim feeds: %w", err)
	}
	return n > 0, nil
}

// WorkspaceExposureReleaseFeeds clears the feed lease only while holder
// holds it.
func WorkspaceExposureReleaseFeeds(ctx context.Context, q Querier, tenantID, id, holder string) error {
	if holder == "" {
		return nil
	}
	if _, err := q.Exec(ctx, `UPDATE workspace_exposures SET feed_lease_holder = NULL, feed_lease_expires_at = NULL
		WHERE tenant_id = ? AND id = ? AND feed_lease_holder = ?`, tenantID, id, holder); err != nil {
		return fmt.Errorf("workspace exposure release feeds: %w", err)
	}
	return nil
}

// WorkspaceExposureListFed reads every tenant's live rows with feeds, by
// id (the workspace_exposures_fed partial index). A parked surface's are
// left out: no run stands behind them (RFC IH D30).
func WorkspaceExposureListFed(ctx context.Context, q Querier) ([]store.WorkspaceExposure, error) {
	rows, err := q.Query(ctx, `SELECT `+exposureCols+` FROM workspace_exposures WHERE `+exposureLive+` AND fluid_feeds IS NOT NULL AND owner_state = ? ORDER BY id`,
		store.WorkspaceExposureOwnerRun)
	if err != nil {
		return nil, fmt.Errorf("workspace exposure list fed: %w", err)
	}
	return collectExposures(q.Dialect(), rows)
}

// WorkspaceExposureSetPresenceEvents sets the live row's presence_events
// (RFC IH §6.8).
func WorkspaceExposureSetPresenceEvents(ctx context.Context, q Querier, tenantID, id string, on bool) (bool, error) {
	n, err := q.Exec(ctx, `UPDATE workspace_exposures SET presence_events = ? WHERE tenant_id = ? AND id = ? AND `+exposureLive, on, tenantID, id)
	if err != nil {
		return false, fmt.Errorf("workspace exposure set presence events: %w", err)
	}
	return n > 0, nil
}
