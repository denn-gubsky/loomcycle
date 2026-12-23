package sqlshared

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// SurfaceMedia* implements store.SurfaceMediaStore for both stores (RFC IR).
//
// surface_media_usage holds one row per tenant: the bytes the tenant stores
// and the row every writer of that tenant's media or refs locks first (an
// upsert locks the row on Postgres; SQLite has one writer). Put, SetRefs and
// the collectors of one tenant are therefore serialised, which closes two
// races: two puts cannot both pass the bound, and a collector cannot delete a
// media between a SetRefs checking it exists and inserting its ref. The row's
// bytes are kept by every writer in the same transaction as the rows they
// add or remove, so reading the usage is one point lookup.

// lockSurfaceMediaUsage takes tenantID's usage row, creating it at 0.
func lockSurfaceMediaUsage(ctx context.Context, tx Querier, tenantID string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO surface_media_usage (tenant_id, bytes) VALUES (?, 0)
		ON CONFLICT (tenant_id) DO UPDATE SET bytes = surface_media_usage.bytes`, tenantID); err != nil {
		return fmt.Errorf("surface_media_usage lock: %w", err)
	}
	return nil
}

// SurfaceMediaPut stores m unless the tenant holds its hash already.
func SurfaceMediaPut(ctx context.Context, db DB, m store.SurfaceMedia, maxTenantBytes int64) (store.SurfaceMedia, error) {
	if m.SHA256 == "" || m.MediaType == "" || m.Size <= 0 || int64(len(m.Data)) != m.Size {
		return store.SurfaceMedia{}, errors.New("surface_media: sha256, media_type and data of its size are required")
	}
	// The hash is the media's name on every page that shows it; a caller
	// that named bytes by another hash would let one picture answer for
	// another, so the store checks it rather than trusting it.
	sum := sha256.Sum256(m.Data)
	if hex.EncodeToString(sum[:]) != m.SHA256 {
		return store.SurfaceMedia{}, errors.New("surface_media: sha256 is not the hash of data")
	}
	now := time.Now().UTC()
	var out store.SurfaceMedia
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		if err := lockSurfaceMediaUsage(ctx, tx, m.TenantID); err != nil {
			return err
		}
		n, err := tx.Exec(ctx, `UPDATE surface_media SET created_at = ? WHERE tenant_id = ? AND sha256 = ?`,
			d.TimeArg(now), m.TenantID, m.SHA256)
		if err != nil {
			return err
		}
		if n == 0 {
			if err := reserveSurfaceMedia(ctx, tx, m.TenantID, m.Size, maxTenantBytes); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO surface_media (tenant_id, sha256, media_type, size, width, height, frames, duration_ms, data, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				m.TenantID, m.SHA256, m.MediaType, m.Size, m.Width, m.Height, m.Frames, m.DurationMS, m.Data, d.TimeArg(now)); err != nil {
				return fmt.Errorf("surface_media insert: %w", err)
			}
		}
		out, err = surfaceMediaRow(ctx, tx, m.TenantID, m.SHA256, false)
		return err
	})
	if err != nil {
		var quota *store.ErrSurfaceMediaQuota
		if errors.As(err, &quota) {
			return store.SurfaceMedia{}, err
		}
		return store.SurfaceMedia{}, fmt.Errorf("surface_media put: %w", err)
	}
	return out, nil
}

// reserveSurfaceMedia adds size to tenantID's usage, or refuses it past
// maxTenantBytes. It takes the usage row, which the caller's transaction then
// holds.
func reserveSurfaceMedia(ctx context.Context, tx Querier, tenantID string, size, maxTenantBytes int64) error {
	if err := lockSurfaceMediaUsage(ctx, tx, tenantID); err != nil {
		return err
	}
	var used int64
	if err := tx.QueryRow(ctx, `SELECT bytes FROM surface_media_usage WHERE tenant_id = ?`, tenantID).Scan(&used); err != nil {
		return err
	}
	if size > maxTenantBytes-used {
		return &store.ErrSurfaceMediaQuota{Used: used, Adding: size, Limit: maxTenantBytes}
	}
	_, err := tx.Exec(ctx, `UPDATE surface_media_usage SET bytes = bytes + ? WHERE tenant_id = ?`, size, tenantID)
	return err
}

func surfaceMediaRow(ctx context.Context, q Querier, tenantID, sha string, withData bool) (store.SurfaceMedia, error) {
	out := store.SurfaceMedia{TenantID: tenantID, SHA256: sha}
	var blob string
	cols := `media_type, size, width, height, frames, duration_ms, blob_id, created_at`
	dest := []any{&out.MediaType, &out.Size, &out.Width, &out.Height, &out.Frames, &out.DurationMS, &blob, q.Dialect().TimeDest(&out.CreatedAt)}
	if withData {
		cols += `, data`
		dest = append(dest, &out.Data)
	}
	err := q.QueryRow(ctx, `SELECT `+cols+` FROM surface_media WHERE tenant_id = ? AND sha256 = ?`, tenantID, sha).Scan(dest...)
	if err != nil {
		return store.SurfaceMedia{}, NotFound(err, "surface_media", sha)
	}
	if withData && blob != "" {
		// Its data column is empty: answering it would pass for an empty file.
		return store.SurfaceMedia{}, errors.New("surface_media: held in parts, not read whole")
	}
	return out, nil
}

// SurfaceMediaGet is tenantID's media sha256, bytes included.
func SurfaceMediaGet(ctx context.Context, q Querier, tenantID, sha string) (store.SurfaceMedia, error) {
	return surfaceMediaRow(ctx, q, tenantID, sha, true)
}

// SurfaceMediaMissing is the shas tenantID does not hold, each once.
func SurfaceMediaMissing(ctx context.Context, q Querier, tenantID string, shas []string) ([]string, error) {
	var missing []string
	seen := map[string]bool{}
	for _, sha := range shas {
		if seen[sha] {
			continue
		}
		seen[sha] = true
		var one int
		err := q.QueryRow(ctx, `SELECT 1 FROM surface_media WHERE tenant_id = ? AND sha256 = ?`, tenantID, sha).Scan(&one)
		if IsNoRows(err) {
			missing = append(missing, sha)
			continue
		}
		if err != nil {
			return nil, err
		}
	}
	return missing, nil
}

// SurfaceMediaUsage is the bytes of media tenantID stores.
func SurfaceMediaUsage(ctx context.Context, q Querier, tenantID string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT bytes FROM surface_media_usage WHERE tenant_id = ?`, tenantID).Scan(&n)
	if IsNoRows(err) {
		return 0, nil
	}
	return n, err
}

// SurfaceMediaSetRefs replaces exposureID's refs with shas in one transaction.
func SurfaceMediaSetRefs(ctx context.Context, db DB, tenantID, exposureID string, shas []string) error {
	if exposureID == "" {
		return errors.New("surface_media_refs: exposure_id is required")
	}
	return db.InTx(ctx, func(tx Querier) error {
		return setSurfaceMediaRefs(ctx, tx, tenantID, exposureID, shas)
	})
}

// setSurfaceMediaRefs replaces exposureID's refs inside the caller's
// transaction; one hash the tenant does not hold refuses them all.
func setSurfaceMediaRefs(ctx context.Context, tx Querier, tenantID, exposureID string, shas []string) error {
	if err := lockSurfaceMediaUsage(ctx, tx, tenantID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM surface_media_refs WHERE tenant_id = ? AND exposure_id = ?`, tenantID, exposureID); err != nil {
		return err
	}
	for _, sha := range shas {
		var one int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM surface_media WHERE tenant_id = ? AND sha256 = ?`, tenantID, sha).Scan(&one); err != nil {
			return NotFound(err, "surface_media", sha)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO surface_media_refs (tenant_id, exposure_id, sha256) VALUES (?, ?, ?)
			ON CONFLICT (tenant_id, exposure_id, sha256) DO NOTHING`, tenantID, exposureID, sha); err != nil {
			return err
		}
	}
	return nil
}

// WorkspaceExposureSetTreeMedia is WorkspaceExposureSetTree with the
// exposure's media refs replaced by shas in the same transaction: the refs
// always describe the tree that won its compare-and-set, never an older
// write's that finished later. A lost compare-and-set writes neither.
func WorkspaceExposureSetTreeMedia(ctx context.Context, db DB, tenantID, id string, from, to *string, shas []string) (bool, error) {
	var won bool
	err := db.InTx(ctx, func(tx Querier) error {
		var err error
		if won, err = WorkspaceExposureSetTree(ctx, tx, tenantID, id, from, to); err != nil || !won {
			return err
		}
		return setSurfaceMediaRefs(ctx, tx, tenantID, id, shas)
	})
	if err != nil {
		return false, err
	}
	return won, nil
}

// SurfaceMediaDropRefs drops every ref of exposureID.
func SurfaceMediaDropRefs(ctx context.Context, q Querier, tenantID, exposureID string) error {
	_, err := q.Exec(ctx, `DELETE FROM surface_media_refs WHERE tenant_id = ? AND exposure_id = ?`, tenantID, exposureID)
	return err
}

// dropSurfaceMediaRefsOf drops the refs of every exposure of workspace
// workspaceID, inside the caller's transaction.
func dropSurfaceMediaRefsOf(ctx context.Context, q Querier, tenantID, workspaceID string) error {
	_, err := q.Exec(ctx, `DELETE FROM surface_media_refs WHERE tenant_id = ? AND exposure_id IN
		(SELECT id FROM workspace_exposures WHERE tenant_id = ? AND workspace_id = ?)`, tenantID, tenantID, workspaceID)
	return err
}

// SurfaceMediaOfSubject is the media subject's own surfaces refer to, split
// by whether another user's surface refers to each too.
func SurfaceMediaOfSubject(ctx context.Context, q Querier, tenantID, subject string) ([]string, []string, error) {
	rows, err := q.Query(ctx, `SELECT r.sha256, MAX(CASE WHEN e.user_id = ? THEN 0 ELSE 1 END)
		FROM surface_media_refs r JOIN workspace_exposures e ON e.tenant_id = r.tenant_id AND e.id = r.exposure_id
		WHERE r.tenant_id = ? AND r.sha256 IN (
			SELECT r2.sha256 FROM surface_media_refs r2 JOIN workspace_exposures e2 ON e2.tenant_id = r2.tenant_id AND e2.id = r2.exposure_id
			WHERE r2.tenant_id = ? AND e2.user_id = ?)
		GROUP BY r.sha256 ORDER BY r.sha256`, subject, tenantID, tenantID, subject)
	if err != nil {
		return nil, nil, fmt.Errorf("surface_media of subject: %w", err)
	}
	defer rows.Close()
	var only, shared []string
	for rows.Next() {
		var sha string
		var other int
		if err := rows.Scan(&sha, &other); err != nil {
			return nil, nil, fmt.Errorf("surface_media of subject: %w", err)
		}
		if other == 0 {
			only = append(only, sha)
		} else {
			shared = append(shared, sha)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("surface_media of subject: %w", err)
	}
	return only, shared, nil
}

// SurfaceMediaRelease removes those of shas nothing refers to now, with no
// grace.
func SurfaceMediaRelease(ctx context.Context, db DB, tenantID string, shas []string) (int, int64, error) {
	if len(shas) == 0 {
		return 0, 0, nil
	}
	keys := make([]surfaceMediaKey, 0, len(shas))
	for _, sha := range shas {
		keys = append(keys, surfaceMediaKey{tenant: tenantID, sha: sha})
	}
	removed, freed, err := deleteUnreferencedSurfaceMedia(ctx, db, keys, nil)
	if err != nil {
		return removed, freed, fmt.Errorf("surface_media release: %w", err)
	}
	return removed, freed, nil
}

type surfaceMediaKey struct{ tenant, sha string }

// SurfaceMediaCollect removes at most limit unreferenced media older than
// olderThan, across tenants.
func SurfaceMediaCollect(ctx context.Context, db DB, olderThan time.Time, limit int) (int, int64, error) {
	if limit <= 0 {
		return 0, 0, nil
	}
	keys, err := unreferencedSurfaceMedia(ctx, db, olderThan, limit)
	if err != nil {
		return 0, 0, fmt.Errorf("surface_media collect: %w", err)
	}
	removed, freed, err := deleteUnreferencedSurfaceMedia(ctx, db, keys, &olderThan)
	if err != nil {
		return removed, freed, fmt.Errorf("surface_media collect: %w", err)
	}
	return removed, freed, nil
}

func unreferencedSurfaceMedia(ctx context.Context, q Querier, olderThan time.Time, limit int) ([]surfaceMediaKey, error) {
	rows, err := q.Query(ctx, `SELECT m.tenant_id, m.sha256 FROM surface_media m
		WHERE m.created_at < ? AND NOT EXISTS (
			SELECT 1 FROM surface_media_refs r WHERE r.tenant_id = m.tenant_id AND r.sha256 = m.sha256)
		ORDER BY m.created_at LIMIT ?`, q.Dialect().TimeArg(olderThan), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []surfaceMediaKey
	for rows.Next() {
		var k surfaceMediaKey
		if err := rows.Scan(&k.tenant, &k.sha); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// deleteUnreferencedSurfaceMedia deletes the candidate keys, one at a time.
func deleteUnreferencedSurfaceMedia(ctx context.Context, db DB, keys []surfaceMediaKey, olderThan *time.Time) (int, int64, error) {
	return deleteEachSurfaceMedia(ctx, db, len(keys), func(tx Querier, i int) (int64, bool, error) {
		return deleteSurfaceMediaIfUnreferenced(ctx, tx, keys[i], olderThan)
	})
}

const (
	// surfaceMediaPauseBytes is how much is deleted between two pauses of
	// surfaceMediaPause.
	surfaceMediaPauseBytes = 64 << 20
	surfaceMediaPause      = 150 * time.Millisecond
	// surfaceMediaMaxFailures in a row end a round of deletes: it is then the
	// database that fails, not one file, and on SQLite each waits 5 s.
	surfaceMediaMaxFailures = 3
)

// deleteEachSurfaceMedia calls del for each of n files (media or stages),
// each in a transaction of its own, since one may be a video of 2 GiB. One
// that fails does not keep the rest; the counts are of what went, beside the
// joined errors.
//
// Between large deletes it pauses. SQLite's busy handler polls, at up to
// 100 ms, and does not queue: with the transactions back to back a waiting
// writer finds the lock taken at every poll until it gives up.
func deleteEachSurfaceMedia(ctx context.Context, db DB, n int, del func(tx Querier, i int) (size int64, gone bool, err error)) (int, int64, error) {
	var removed, failures int
	var freed, sincePause int64
	var errs []error
	for i := range n {
		if sincePause >= surfaceMediaPauseBytes {
			sincePause = 0
			select {
			case <-ctx.Done():
				return removed, freed, errors.Join(append(errs, ctx.Err())...)
			case <-time.After(surfaceMediaPause):
			}
		}
		var size int64
		var gone bool
		err := db.InTx(ctx, func(tx Querier) error {
			var err error
			size, gone, err = del(tx, i)
			return err
		})
		if err != nil {
			errs = append(errs, err)
			if failures++; failures == surfaceMediaMaxFailures || ctx.Err() != nil {
				break
			}
			continue
		}
		failures = 0
		if gone {
			removed++
			freed += size
			sincePause += size
		}
	}
	return removed, freed, errors.Join(errs...)
}

// deleteSurfaceMediaIfUnreferenced deletes k under its tenant's usage row
// lock. The candidate was read before the lock was held, so the delete
// re-checks that the row is still unreferenced (and, with olderThan, still
// old: a put since restarted its grace).
func deleteSurfaceMediaIfUnreferenced(ctx context.Context, tx Querier, k surfaceMediaKey, olderThan *time.Time) (int64, bool, error) {
	if err := lockSurfaceMediaUsage(ctx, tx, k.tenant); err != nil {
		return 0, false, err
	}
	var size int64
	var blob string
	err := tx.QueryRow(ctx, `SELECT size, blob_id FROM surface_media WHERE tenant_id = ? AND sha256 = ?`, k.tenant, k.sha).Scan(&size, &blob)
	if IsNoRows(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	query := `DELETE FROM surface_media WHERE tenant_id = ? AND sha256 = ? AND NOT EXISTS (
		SELECT 1 FROM surface_media_refs r WHERE r.tenant_id = surface_media.tenant_id AND r.sha256 = surface_media.sha256)`
	args := []any{k.tenant, k.sha}
	if olderThan != nil {
		query += ` AND created_at < ?`
		args = append(args, tx.Dialect().TimeArg(*olderThan))
	}
	n, err := tx.Exec(ctx, query, args...)
	if err != nil || n == 0 {
		return 0, false, err
	}
	// A picture has no parts: its blob id '' matches none.
	return size, true, dropSurfaceMediaBlob(ctx, tx, k.tenant, blob, size)
}
