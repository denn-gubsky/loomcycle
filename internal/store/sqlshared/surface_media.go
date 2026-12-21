package sqlshared

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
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
			var used int64
			if err := tx.QueryRow(ctx, `SELECT bytes FROM surface_media_usage WHERE tenant_id = ?`, m.TenantID).Scan(&used); err != nil {
				return err
			}
			if used+m.Size > maxTenantBytes {
				return &store.ErrSurfaceMediaQuota{Used: used, Adding: m.Size, Limit: maxTenantBytes}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO surface_media (tenant_id, sha256, media_type, size, width, height, frames, data, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				m.TenantID, m.SHA256, m.MediaType, m.Size, m.Width, m.Height, m.Frames, m.Data, d.TimeArg(now)); err != nil {
				return fmt.Errorf("surface_media insert: %w", err)
			}
			if _, err := tx.Exec(ctx, `UPDATE surface_media_usage SET bytes = bytes + ? WHERE tenant_id = ?`, m.Size, m.TenantID); err != nil {
				return err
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

func surfaceMediaRow(ctx context.Context, q Querier, tenantID, sha string, withData bool) (store.SurfaceMedia, error) {
	out := store.SurfaceMedia{TenantID: tenantID, SHA256: sha}
	cols := `media_type, size, width, height, frames, created_at`
	dest := []any{&out.MediaType, &out.Size, &out.Width, &out.Height, &out.Frames, q.Dialect().TimeDest(&out.CreatedAt)}
	if withData {
		cols += `, data`
		dest = append(dest, &out.Data)
	}
	err := q.QueryRow(ctx, `SELECT `+cols+` FROM surface_media WHERE tenant_id = ? AND sha256 = ?`, tenantID, sha).Scan(dest...)
	if err != nil {
		return store.SurfaceMedia{}, NotFound(err, "surface_media", sha)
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

// SurfaceMediaCountReleasable counts tenantID's media that no exposure of
// another user refers to: what collecting the tenant would remove once
// subject's surfaces are gone.
func SurfaceMediaCountReleasable(ctx context.Context, q Querier, tenantID, subject string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM surface_media m WHERE m.tenant_id = ? AND NOT EXISTS (
		SELECT 1 FROM surface_media_refs r JOIN workspace_exposures e ON e.tenant_id = r.tenant_id AND e.id = r.exposure_id
		WHERE r.tenant_id = m.tenant_id AND r.sha256 = m.sha256 AND e.user_id <> ?)`, tenantID, subject).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("surface_media count releasable: %w", err)
	}
	return n, nil
}

type surfaceMediaKey struct{ tenant, sha string }

// SurfaceMediaCollect removes at most limit unreferenced media older than
// olderThan, across tenants.
func SurfaceMediaCollect(ctx context.Context, db DB, olderThan time.Time, limit int) (int, int64, error) {
	if limit <= 0 {
		return 0, 0, nil
	}
	var removed int
	var freed int64
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		rows, err := tx.Query(ctx, `SELECT m.tenant_id, m.sha256 FROM surface_media m
			WHERE m.created_at < ? AND NOT EXISTS (
				SELECT 1 FROM surface_media_refs r WHERE r.tenant_id = m.tenant_id AND r.sha256 = m.sha256)
			ORDER BY m.created_at LIMIT ?`, d.TimeArg(olderThan), limit)
		if err != nil {
			return err
		}
		var keys []surfaceMediaKey
		for rows.Next() {
			var k surfaceMediaKey
			if err := rows.Scan(&k.tenant, &k.sha); err != nil {
				rows.Close()
				return err
			}
			keys = append(keys, k)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		removed, freed, err = deleteUnreferencedSurfaceMedia(ctx, tx, keys, &olderThan)
		return err
	})
	if err != nil {
		return 0, 0, fmt.Errorf("surface_media collect: %w", err)
	}
	return removed, freed, nil
}

// SurfaceMediaCollectTenant removes every unreferenced media of tenantID.
func SurfaceMediaCollectTenant(ctx context.Context, db DB, tenantID string) (int, int64, error) {
	var removed int
	var freed int64
	err := db.InTx(ctx, func(tx Querier) error {
		rows, err := tx.Query(ctx, `SELECT m.sha256 FROM surface_media m
			WHERE m.tenant_id = ? AND NOT EXISTS (
				SELECT 1 FROM surface_media_refs r WHERE r.tenant_id = m.tenant_id AND r.sha256 = m.sha256)`, tenantID)
		if err != nil {
			return err
		}
		var keys []surfaceMediaKey
		for rows.Next() {
			k := surfaceMediaKey{tenant: tenantID}
			if err := rows.Scan(&k.sha); err != nil {
				rows.Close()
				return err
			}
			keys = append(keys, k)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		removed, freed, err = deleteUnreferencedSurfaceMedia(ctx, tx, keys, nil)
		return err
	})
	if err != nil {
		return 0, 0, fmt.Errorf("surface_media collect tenant: %w", err)
	}
	return removed, freed, nil
}

// deleteUnreferencedSurfaceMedia deletes the candidate keys, each tenant's
// under its usage row lock. The candidates were read before the locks were
// held, so each delete re-checks that the row is still unreferenced (and,
// with olderThan, still old: a put since restarted its grace) and counts only
// the rows it removed. Tenants are locked in sorted order so two collectors
// never wait on each other's locks in a cycle.
func deleteUnreferencedSurfaceMedia(ctx context.Context, tx Querier, keys []surfaceMediaKey, olderThan *time.Time) (int, int64, error) {
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].tenant != keys[j].tenant {
			return keys[i].tenant < keys[j].tenant
		}
		return keys[i].sha < keys[j].sha
	})
	d := tx.Dialect()
	var removed int
	var freed int64
	for i := 0; i < len(keys); {
		tenant := keys[i].tenant
		if err := lockSurfaceMediaUsage(ctx, tx, tenant); err != nil {
			return 0, 0, err
		}
		var tenantFreed int64
		for ; i < len(keys) && keys[i].tenant == tenant; i++ {
			var size int64
			err := tx.QueryRow(ctx, `SELECT size FROM surface_media WHERE tenant_id = ? AND sha256 = ?`, tenant, keys[i].sha).Scan(&size)
			if IsNoRows(err) {
				continue
			}
			if err != nil {
				return 0, 0, err
			}
			query := `DELETE FROM surface_media WHERE tenant_id = ? AND sha256 = ? AND NOT EXISTS (
				SELECT 1 FROM surface_media_refs r WHERE r.tenant_id = surface_media.tenant_id AND r.sha256 = surface_media.sha256)`
			args := []any{tenant, keys[i].sha}
			if olderThan != nil {
				query += ` AND created_at < ?`
				args = append(args, d.TimeArg(*olderThan))
			}
			n, err := tx.Exec(ctx, query, args...)
			if err != nil {
				return 0, 0, err
			}
			if n == 1 {
				removed++
				tenantFreed += size
			}
		}
		if tenantFreed > 0 {
			if _, err := tx.Exec(ctx, `UPDATE surface_media_usage SET bytes = bytes - ? WHERE tenant_id = ?`, tenantFreed, tenant); err != nil {
				return 0, 0, err
			}
			freed += tenantFreed
		}
	}
	return removed, freed, nil
}
