package sqlshared

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC IH P4a: a FluidUI surface that outlives its run. See
// internal/store/workspace_exposures.go for the contract.

// WorkspaceExposureSetPersistWith is a compare-and-set on the live row's
// persist column. Setting a record where there was none counts the user's
// other live persistent rows in the same transaction, so two surfaces made
// persistent at once cannot both pass a bound of one under SQLite's
// BEGIN IMMEDIATE (inTx); under Postgres' read committed they may, for a
// moment, as an exposure's own create may.
func WorkspaceExposureSetPersistWith(ctx context.Context, tenantID, id string, from, to *string, maxPerUser int, inTx func(func(Querier) error) error) (bool, error) {
	var n int64
	err := inTx(func(tx Querier) error {
		if to != nil && from == nil && maxPerUser > 0 {
			var user string
			err := tx.QueryRow(ctx, `SELECT user_id FROM workspace_exposures WHERE tenant_id = ? AND id = ? AND `+exposureLive, tenantID, id).Scan(&user)
			if IsNoRows(err) {
				return nil
			}
			if err != nil {
				return err
			}
			var held int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM workspace_exposures WHERE tenant_id = ? AND user_id = ? AND id <> ? AND persist IS NOT NULL AND `+exposureLive,
				tenantID, user, id).Scan(&held); err != nil {
				return err
			}
			if held >= maxPerUser {
				return &store.ErrPersistLimit{Max: maxPerUser}
			}
		}
		cond, args := textIs("persist", from, []any{to, tenantID, id})
		var err error
		n, err = tx.Exec(ctx, `UPDATE workspace_exposures SET persist = ? WHERE tenant_id = ? AND id = ? AND `+exposureLive+` AND `+cond, args...)
		return err
	})
	var lim *store.ErrPersistLimit
	if errors.As(err, &lim) {
		return false, err
	}
	if err != nil {
		return false, fmt.Errorf("workspace exposure set persist: %w", err)
	}
	return n > 0, nil
}

// WorkspaceExposurePark parks the live persistent row runID holds, and ends
// its feed lease in the same write: a parked surface's feeds stop (D30).
func WorkspaceExposurePark(ctx context.Context, q Querier, tenantID, id, runID, persist string, at time.Time) (bool, error) {
	if runID == "" || persist == "" {
		return false, fmt.Errorf("workspace exposure park: the run and the record are required")
	}
	d := q.Dialect()
	n, err := q.Exec(ctx, `UPDATE workspace_exposures SET owner_state = ?, run_id = '', parked_at = ?, last_used_at = ?, persist = ?,
		feed_lease_holder = NULL, feed_lease_expires_at = NULL
		WHERE tenant_id = ? AND id = ? AND `+exposureLive+` AND persist IS NOT NULL AND owner_state = ? AND run_id = ?`,
		store.WorkspaceExposureOwnerParked, d.TimeArg(at.UTC()), d.TimeArg(at.UTC()), persist,
		tenantID, id, store.WorkspaceExposureOwnerRun, runID)
	if err != nil {
		return false, fmt.Errorf("workspace exposure park: %w", err)
	}
	return n > 0, nil
}

// WorkspaceExposureAdopt gives a live parked row to runID and clears its
// feeds in the same statement, matching only while they are feedsFrom.
func WorkspaceExposureAdopt(ctx context.Context, q Querier, tenantID, id, runID string, feedsFrom *string, at time.Time) (bool, error) {
	if runID == "" {
		return false, fmt.Errorf("workspace exposure adopt: the run is required")
	}
	cond, args := textIs("fluid_feeds", feedsFrom, []any{store.WorkspaceExposureOwnerRun, runID, q.Dialect().TimeArg(at.UTC()),
		tenantID, id, store.WorkspaceExposureOwnerParked})
	n, err := q.Exec(ctx, `UPDATE workspace_exposures SET owner_state = ?, run_id = ?, parked_at = NULL, last_used_at = ?,
		fluid_feeds = NULL, feed_lease_holder = NULL, feed_lease_expires_at = NULL
		WHERE tenant_id = ? AND id = ? AND `+exposureLive+` AND persist IS NOT NULL AND owner_state = ? AND `+cond, args...)
	if err != nil {
		return false, fmt.Errorf("workspace exposure adopt: %w", err)
	}
	return n > 0, nil
}

// WorkspaceExposureListParked reads every tenant's live parked rows.
func WorkspaceExposureListParked(ctx context.Context, q Querier) ([]store.WorkspaceExposure, error) {
	rows, err := q.Query(ctx, `SELECT `+exposureCols+` FROM workspace_exposures WHERE owner_state = ? AND `+exposureLive+` ORDER BY parked_at, id`,
		store.WorkspaceExposureOwnerParked)
	if err != nil {
		return nil, fmt.Errorf("workspace exposure list parked: %w", err)
	}
	return collectExposures(q.Dialect(), rows)
}

// exposureBriefCols is exposureCols with the large columns (tree, data,
// feeds, design) read as NULL, in the same order, so scanExposure reads it.
var exposureBriefCols = strings.NewReplacer(
	"fluid_tree", "CAST(NULL AS TEXT)", "fluid_data", "CAST(NULL AS TEXT)",
	"fluid_feeds", "CAST(NULL AS TEXT)", "fluid_design", "CAST(NULL AS TEXT)").Replace(exposureCols)

// WorkspaceExposureListLiveBrief reads every tenant's live rows without
// their large columns.
func WorkspaceExposureListLiveBrief(ctx context.Context, q Querier) ([]store.WorkspaceExposure, error) {
	rows, err := q.Query(ctx, `SELECT `+exposureBriefCols+` FROM workspace_exposures WHERE `+exposureLive+` ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("workspace exposure list live: %w", err)
	}
	return collectExposures(q.Dialect(), rows)
}

// WorkspaceExposureAssetsPutWith replaces a live row's assets in one
// transaction.
func WorkspaceExposureAssetsPutWith(ctx context.Context, tenantID, id string, assets []store.WorkspaceExposureAsset, inTx func(func(Querier) error) error) error {
	err := inTx(func(tx Querier) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM workspace_exposures WHERE tenant_id = ? AND id = ? AND `+exposureLive, tenantID, id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return &store.ErrNotFound{Kind: "workspace_exposure", ID: id}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM workspace_exposure_assets WHERE tenant_id = ? AND exposure_id = ?`, tenantID, id); err != nil {
			return err
		}
		for _, a := range assets {
			if _, err := tx.Exec(ctx, `INSERT INTO workspace_exposure_assets (tenant_id, exposure_id, path, sha256, media_type, size, bytes) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				tenantID, id, a.Path, a.SHA256, a.MediaType, int64(len(a.Bytes)), a.Bytes); err != nil {
				return err
			}
		}
		return nil
	})
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return err
	}
	if err != nil {
		return fmt.Errorf("workspace exposure assets put: %w", err)
	}
	return nil
}

// WorkspaceExposureAssetGet reads one asset of a live row: a closed row's
// went with its close, and this holds even against one a store kept.
func WorkspaceExposureAssetGet(ctx context.Context, q Querier, tenantID, id, path string) (store.WorkspaceExposureAsset, error) {
	a := store.WorkspaceExposureAsset{TenantID: tenantID, ExposureID: id, Path: path}
	err := q.QueryRow(ctx, `SELECT a.sha256, a.media_type, a.size, a.bytes FROM workspace_exposure_assets a
		JOIN workspace_exposures e ON e.tenant_id = a.tenant_id AND e.id = a.exposure_id
		WHERE a.tenant_id = ? AND a.exposure_id = ? AND a.path = ? AND e.closed_at IS NULL`,
		tenantID, id, path).Scan(&a.SHA256, &a.MediaType, &a.Size, &a.Bytes)
	if err != nil {
		return store.WorkspaceExposureAsset{}, NotFound(err, "workspace_exposure_asset", path)
	}
	return a, nil
}

// deleteExposureAssets removes the assets and the presence rows (RFC IH
// §6.8) of exposure id.
func deleteExposureAssets(ctx context.Context, q Querier, tenantID, id string) error {
	if _, err := q.Exec(ctx, `DELETE FROM workspace_exposure_presence WHERE tenant_id = ? AND exposure_id = ?`, tenantID, id); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM workspace_exposure_assets WHERE tenant_id = ? AND exposure_id = ?`, tenantID, id)
	return err
}

// deleteExposureAssetsOf removes the assets and the presence rows of every
// exposure of a workspace.
func deleteExposureAssetsOf(ctx context.Context, q Querier, tenantID, workspaceID string) error {
	if _, err := q.Exec(ctx, `DELETE FROM workspace_exposure_presence WHERE tenant_id = ? AND exposure_id IN
		(SELECT id FROM workspace_exposures WHERE tenant_id = ? AND workspace_id = ?)`, tenantID, tenantID, workspaceID); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM workspace_exposure_assets WHERE tenant_id = ? AND exposure_id IN
		(SELECT id FROM workspace_exposures WHERE tenant_id = ? AND workspace_id = ?)`, tenantID, tenantID, workspaceID)
	return err
}

// ChannelDropWorkspaceChannels deletes, under one workspace's prefix, the
// messages, cursors and hook progress of the channels names matches, or
// with keep of every channel it does not match — see
// store.Store.ChannelDropWorkspaceChannels. Each name is relative to the
// prefix: matched exactly, or as a prefix when it ends in "/". Names are
// compared with substr and =, never LIKE, so no character is a wildcard.
func ChannelDropWorkspaceChannels(ctx context.Context, db DB, tenantID, prefix string, names []string, keep bool) (int, error) {
	if !wsspec.IsWorkspaceChannelPrefix(prefix) {
		return 0, fmt.Errorf("channel drop: %q is not one workspace's channel prefix", prefix)
	}
	if len(names) == 0 && !keep {
		return 0, nil
	}
	cond := `tenant_id = ? AND substr(channel, 1, ?) = ?`
	args := []any{tenantID, utf8.RuneCountInString(prefix), prefix}
	if len(names) > 0 {
		var match []string
		for _, n := range names {
			if n == "" {
				return 0, fmt.Errorf("channel drop: an empty name")
			}
			full := prefix + n
			if strings.HasSuffix(n, "/") {
				match = append(match, `substr(channel, 1, ?) = ?`)
				args = append(args, utf8.RuneCountInString(full), full)
				continue
			}
			match = append(match, `channel = ?`)
			args = append(args, full)
		}
		if keep {
			cond += ` AND NOT (` + strings.Join(match, ` OR `) + `)`
		} else {
			cond += ` AND (` + strings.Join(match, ` OR `) + `)`
		}
	}
	var dropped int64
	err := db.InTx(ctx, func(tx Querier) error {
		var err error
		if dropped, err = tx.Exec(ctx, `DELETE FROM channel_messages WHERE `+cond, args...); err != nil {
			return err
		}
		for _, table := range []string{"channel_cursors", "channel_hook_state"} {
			if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE `+cond, args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("channel drop workspace channels: %w", err)
	}
	return int(dropped), nil
}

// UserLastDeletedAt reads the latest deletion mark of a user.
func UserLastDeletedAt(ctx context.Context, q Querier, tenantID, subject string) (time.Time, bool, error) {
	var at time.Time
	err := q.QueryRow(ctx, `SELECT deleted_at FROM user_deletions WHERE tenant_id = ? AND subject = ? ORDER BY deleted_at DESC LIMIT 1`,
		tenantID, subject).Scan(q.Dialect().TimeDest(&at))
	if IsNoRows(err) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("user last deleted at: %w", err)
	}
	return at.UTC(), true, nil
}

// UserDeletionMarks counts a user's deletion marks.
func UserDeletionMarks(ctx context.Context, q Querier, tenantID, subject string) (int, error) {
	var n int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM user_deletions WHERE tenant_id = ? AND subject = ?`, tenantID, subject).Scan(&n); err != nil {
		return 0, fmt.Errorf("user deletion marks: %w", err)
	}
	return n, nil
}
