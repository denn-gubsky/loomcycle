package sqlshared

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Surface media in parts (RFC IR P2): a file is staged part by part, each in
// a transaction of its own so a long copy holds no lock, and committed under
// its hash. Whoever changes a stage's existence takes the tenant's usage row
// first, as every other writer of surface media does; a part's write takes
// only the stage's row, which is what orders it against a seal or a
// collection.

// SurfaceMediaStageOpen reserves size bytes of tenantID's bound for a new
// stage and returns its id.
func SurfaceMediaStageOpen(ctx context.Context, db DB, tenantID string, size, maxTenantBytes int64) (string, error) {
	if size <= 0 {
		return "", errors.New("surface_media stage: size must be positive")
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("surface_media stage: %w", err)
	}
	id := "smb_" + hex.EncodeToString(b[:])
	err := db.InTx(ctx, func(tx Querier) error {
		if err := reserveSurfaceMedia(ctx, tx, tenantID, size, maxTenantBytes); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO surface_media_stages (id, tenant_id, size, sealed, touched_at) VALUES (?, ?, ?, 0, ?)`,
			id, tenantID, size, tx.Dialect().TimeArg(time.Now().UTC()))
		return err
	})
	if err != nil {
		return "", surfaceMediaErr("stage", err)
	}
	return id, nil
}

// SurfaceMediaStagePut writes part idx of an unsealed stage, replacing what
// it held.
func SurfaceMediaStagePut(ctx context.Context, db DB, tenantID, id string, idx int, data []byte) error {
	err := db.InTx(ctx, func(tx Querier) error {
		n, err := tx.Exec(ctx, `UPDATE surface_media_stages SET touched_at = ? WHERE id = ? AND tenant_id = ? AND sealed = 0`,
			tx.Dialect().TimeArg(time.Now().UTC()), id, tenantID)
		if err != nil {
			return err
		}
		if n == 0 {
			return &store.ErrNotFound{Kind: "surface_media_stage", ID: id}
		}
		var size int64
		if err := tx.QueryRow(ctx, `SELECT size FROM surface_media_stages WHERE id = ?`, id).Scan(&size); err != nil {
			return err
		}
		if want := store.SurfaceMediaPartLen(size, idx); want == 0 || len(data) != want {
			return fmt.Errorf("part %d is %d bytes, want %d", idx, len(data), want)
		}
		_, err = tx.Exec(ctx, `INSERT INTO surface_media_parts (blob_id, idx, data) VALUES (?, ?, ?)
			ON CONFLICT (blob_id, idx) DO UPDATE SET data = excluded.data`, id, idx, data)
		return err
	})
	return surfaceMediaErr("stage put", err)
}

// SurfaceMediaStagePart is part idx of a stage.
func SurfaceMediaStagePart(ctx context.Context, q Querier, tenantID, id string, idx int) ([]byte, error) {
	var data []byte
	err := q.QueryRow(ctx, `SELECT p.data FROM surface_media_parts p JOIN surface_media_stages s ON s.id = p.blob_id
		WHERE s.id = ? AND s.tenant_id = ? AND p.idx = ?`, id, tenantID, idx).Scan(&data)
	if err != nil {
		return nil, NotFound(err, "surface_media_stage", id)
	}
	return data, nil
}

// SurfaceMediaStageCommit seals the stage, hashes its parts and turns it
// into the tenant's media m under that hash.
func SurfaceMediaStageCommit(ctx context.Context, db DB, id string, m store.SurfaceMedia) (store.SurfaceMedia, error) {
	if m.MediaType == "" {
		return store.SurfaceMedia{}, errors.New("surface_media commit: media_type is required")
	}
	d := db.Dialect()
	n, err := db.Exec(ctx, `UPDATE surface_media_stages SET sealed = 1, touched_at = ? WHERE id = ? AND tenant_id = ?`,
		d.TimeArg(time.Now().UTC()), id, m.TenantID)
	if err != nil {
		return store.SurfaceMedia{}, surfaceMediaErr("commit", err)
	}
	if n == 0 {
		return store.SurfaceMedia{}, &store.ErrNotFound{Kind: "surface_media_stage", ID: id}
	}
	if err := db.QueryRow(ctx, `SELECT size FROM surface_media_stages WHERE id = ?`, id).Scan(&m.Size); err != nil {
		return store.SurfaceMedia{}, surfaceMediaErr("commit", NotFound(err, "surface_media_stage", id))
	}
	var parts int64
	if err := db.QueryRow(ctx, `SELECT COUNT(*) FROM surface_media_parts WHERE blob_id = ?`, id).Scan(&parts); err != nil {
		return store.SurfaceMedia{}, surfaceMediaErr("commit", err)
	}
	if want := (m.Size + store.SurfaceMediaPartSize - 1) / store.SurfaceMediaPartSize; parts != want {
		return store.SurfaceMedia{}, fmt.Errorf("surface_media commit: the stage holds %d of its %d parts", parts, want)
	}
	// Outside the transaction: hashing a long file must not hold the tenant's
	// lock. The seal is what keeps the parts as hashed until the commit.
	h := sha256.New()
	for idx := 0; store.SurfaceMediaPartLen(m.Size, idx) > 0; idx++ {
		part, err := SurfaceMediaStagePart(ctx, db, m.TenantID, id, idx)
		if err != nil {
			return store.SurfaceMedia{}, fmt.Errorf("surface_media commit: part %d: %w", idx, err)
		}
		h.Write(part)
	}
	m.SHA256 = hex.EncodeToString(h.Sum(nil))
	var out store.SurfaceMedia
	err = db.InTx(ctx, func(tx Querier) error {
		if err := lockSurfaceMediaUsage(ctx, tx, m.TenantID); err != nil {
			return err
		}
		n, err := tx.Exec(ctx, `DELETE FROM surface_media_stages WHERE id = ? AND tenant_id = ?`, id, m.TenantID)
		if err != nil {
			return err
		}
		if n == 0 {
			return &store.ErrNotFound{Kind: "surface_media_stage", ID: id}
		}
		now := d.TimeArg(time.Now().UTC())
		held, err := tx.Exec(ctx, `UPDATE surface_media SET created_at = ? WHERE tenant_id = ? AND sha256 = ?`, now, m.TenantID, m.SHA256)
		if err != nil {
			return err
		}
		if held > 0 {
			// The tenant holds these bytes already: the copy goes, and what
			// it reserved.
			if err := dropSurfaceMediaBlob(ctx, tx, m.TenantID, id, m.Size); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `INSERT INTO surface_media
			(tenant_id, sha256, media_type, size, width, height, frames, duration_ms, blob_id, data, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			m.TenantID, m.SHA256, m.MediaType, m.Size, m.Width, m.Height, m.Frames, m.DurationMS, id, []byte{}, now); err != nil {
			return err
		}
		out, err = surfaceMediaRow(ctx, tx, m.TenantID, m.SHA256, false)
		return err
	})
	if err != nil {
		return store.SurfaceMedia{}, surfaceMediaErr("commit", err)
	}
	return out, nil
}

// dropSurfaceMediaBlob deletes a blob's parts and gives its size back to the
// tenant, whose usage row the caller holds.
func dropSurfaceMediaBlob(ctx context.Context, tx Querier, tenantID, id string, size int64) error {
	if _, err := tx.Exec(ctx, `DELETE FROM surface_media_parts WHERE blob_id = ?`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE surface_media_usage SET bytes = bytes - ? WHERE tenant_id = ?`, size, tenantID)
	return err
}

// dropSurfaceMediaStage deletes one stage with its parts and reservation;
// with olderThan, only one still untouched since then. It reports the bytes
// given back and whether the stage was there.
func dropSurfaceMediaStage(ctx context.Context, tx Querier, tenantID, id string, olderThan *time.Time) (int64, bool, error) {
	if err := lockSurfaceMediaUsage(ctx, tx, tenantID); err != nil {
		return 0, false, err
	}
	var size int64
	err := tx.QueryRow(ctx, `SELECT size FROM surface_media_stages WHERE id = ? AND tenant_id = ?`, id, tenantID).Scan(&size)
	if IsNoRows(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	query, args := `DELETE FROM surface_media_stages WHERE id = ? AND tenant_id = ?`, []any{id, tenantID}
	if olderThan != nil {
		query += ` AND touched_at < ?`
		args = append(args, tx.Dialect().TimeArg(*olderThan))
	}
	n, err := tx.Exec(ctx, query, args...)
	if err != nil || n == 0 {
		return 0, false, err
	}
	return size, true, dropSurfaceMediaBlob(ctx, tx, tenantID, id, size)
}

// SurfaceMediaStageDrop abandons a stage; one already gone is no error.
func SurfaceMediaStageDrop(ctx context.Context, db DB, tenantID, id string) error {
	return surfaceMediaErr("stage drop", db.InTx(ctx, func(tx Querier) error {
		_, _, err := dropSurfaceMediaStage(ctx, tx, tenantID, id, nil)
		return err
	}))
}

// SurfaceMediaStageCollect drops at most limit stages untouched since
// olderThan, across tenants, each in a transaction of its own.
func SurfaceMediaStageCollect(ctx context.Context, db DB, olderThan time.Time, limit int) (int, int64, error) {
	if limit <= 0 {
		return 0, 0, nil
	}
	rows, err := db.Query(ctx, `SELECT tenant_id, id FROM surface_media_stages WHERE touched_at < ? ORDER BY touched_at LIMIT ?`,
		db.Dialect().TimeArg(olderThan), limit)
	if err != nil {
		return 0, 0, surfaceMediaErr("stage collect", err)
	}
	var stages [][2]string
	for rows.Next() {
		var s [2]string
		if err := rows.Scan(&s[0], &s[1]); err != nil {
			rows.Close()
			return 0, 0, surfaceMediaErr("stage collect", err)
		}
		stages = append(stages, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, surfaceMediaErr("stage collect", err)
	}
	var removed int
	var freed int64
	var errs []error
	for _, s := range stages {
		var size int64
		var gone bool
		err := db.InTx(ctx, func(tx Querier) error {
			var err error
			size, gone, err = dropSurfaceMediaStage(ctx, tx, s[0], s[1], &olderThan)
			return err
		})
		if err != nil {
			// The next ones still go: the oldest is first in every sweep, and
			// must not keep the rest's reservations by failing.
			errs = append(errs, err)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if gone {
			removed++
			freed += size
		}
	}
	return removed, freed, surfaceMediaErr("stage collect", errors.Join(errs...))
}

// SurfaceMediaStat is tenantID's media sha256 without its bytes.
func SurfaceMediaStat(ctx context.Context, q Querier, tenantID, sha string) (store.SurfaceMedia, error) {
	return surfaceMediaRow(ctx, q, tenantID, sha, false)
}

// SurfaceMediaPart is part idx of tenantID's media sha256, cut from the row
// itself for one not held in parts.
func SurfaceMediaPart(ctx context.Context, q Querier, tenantID, sha string, idx int) ([]byte, error) {
	var size int64
	var blob string
	if err := q.QueryRow(ctx, `SELECT size, blob_id FROM surface_media WHERE tenant_id = ? AND sha256 = ?`, tenantID, sha).Scan(&size, &blob); err != nil {
		return nil, NotFound(err, "surface_media", sha)
	}
	want := store.SurfaceMediaPartLen(size, idx)
	if want == 0 {
		return nil, fmt.Errorf("surface_media: no part %d in %d bytes", idx, size)
	}
	var data []byte
	var err error
	if blob != "" {
		err = q.QueryRow(ctx, `SELECT data FROM surface_media_parts WHERE blob_id = ? AND idx = ?`, blob, idx).Scan(&data)
	} else {
		err = q.QueryRow(ctx, `SELECT substr(data, ?, ?) FROM surface_media WHERE tenant_id = ? AND sha256 = ?`,
			idx*store.SurfaceMediaPartSize+1, want, tenantID, sha).Scan(&data)
	}
	if err != nil {
		return nil, NotFound(err, "surface_media", sha)
	}
	if len(data) != want {
		return nil, fmt.Errorf("surface_media: part %d is %d bytes, want %d", idx, len(data), want)
	}
	return data, nil
}

// surfaceMediaErr names the step in err, keeping the refusals callers match
// as they are.
func surfaceMediaErr(step string, err error) error {
	var quota *store.ErrSurfaceMediaQuota
	var nf *store.ErrNotFound
	if err == nil || errors.As(err, &quota) || errors.As(err, &nf) {
		return err
	}
	return fmt.Errorf("surface_media %s: %w", step, err)
}
