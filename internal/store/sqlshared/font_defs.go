package sqlshared

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// FontDef* implements store.FontDefStore for both stores (RFC HM Amendment 5
// §A5.1): a tenant's own WOFF2 font families and their face files. Every
// read matches the tenant in the query, so no path returns another tenant's
// row or file, even by def_id or hash.

const fontDefCols = `def_id, tenant_id, name, version, parent_def_id, definition, description,
	content_sha256, created_at, created_by, retired`

// fontDefColsD is fontDefCols read through the alias d.
const fontDefColsD = `d.def_id, d.tenant_id, d.name, d.version, d.parent_def_id, d.definition, d.description,
	d.content_sha256, d.created_at, d.created_by, d.retired`

func scanFontDef(d Dialect, r Row) (store.FontDefRow, error) {
	var (
		out store.FontDefRow
		def string
	)
	err := r.Scan(&out.DefID, &out.TenantID, &out.Name, &out.Version, &out.ParentDefID, &def, &out.Description,
		&out.ContentSHA256, d.TimeDest(&out.CreatedAt), &out.CreatedBy, &out.Retired)
	out.Definition = []byte(def)
	return out, err
}

func queryFontDefs(ctx context.Context, q Querier, query string, args ...any) ([]store.FontDefRow, error) {
	d := q.Dialect()
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.FontDefRow
	for rows.Next() {
		r, err := scanFontDef(d, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FontDefCreate appends the next version of (tenant, name) with the files it
// uploads, in one transaction. The transaction first takes the tenant's row
// of font_file_usage (an upsert, which locks the row on Postgres; SQLite has
// one writer), so two creates of one tenant cannot both read the usage before
// the other's files land; it then stores the new files, checks every face the
// definition names is the tenant's, recomputes the usage from font_files and
// refuses the whole write when it is over maxTenantBytes.
func FontDefCreate(ctx context.Context, db DB, row store.FontDefRow, refs []string, files []store.FontFile, maxTenantBytes int64) (store.FontDefRow, error) {
	if row.DefID == "" || row.Name == "" || len(row.Definition) == 0 || row.ContentSHA256 == "" {
		return store.FontDefRow{}, errors.New("font_def: def_id, name, definition and content_sha256 are required")
	}
	row.CreatedAt = time.Now().UTC()
	row.Retired = false
	err := db.InTx(ctx, func(tx Querier) error {
		d := tx.Dialect()
		if _, err := tx.Exec(ctx, `INSERT INTO font_file_usage (tenant_id, bytes) VALUES (?, 0)
			ON CONFLICT (tenant_id) DO UPDATE SET bytes = font_file_usage.bytes`, row.TenantID); err != nil {
			return fmt.Errorf("font_file_usage lock: %w", err)
		}
		var before int64
		if err := tx.QueryRow(ctx, `SELECT CAST(COALESCE(SUM(size), 0) AS BIGINT) FROM font_files WHERE tenant_id = ?`, row.TenantID).Scan(&before); err != nil {
			return err
		}
		for _, f := range files {
			if f.SHA256 == "" || int64(len(f.Data)) != f.Size || f.Size == 0 {
				return errors.New("font_file: sha256 and data of its size are required")
			}
			if _, err := tx.Exec(ctx, `INSERT INTO font_files (tenant_id, sha256, size, data, created_at) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (tenant_id, sha256) DO NOTHING`,
				row.TenantID, f.SHA256, f.Size, f.Data, d.TimeArg(row.CreatedAt)); err != nil {
				return fmt.Errorf("font_file insert: %w", err)
			}
		}
		for _, sha := range refs {
			var one int
			if err := tx.QueryRow(ctx, `SELECT 1 FROM font_files WHERE tenant_id = ? AND sha256 = ?`, row.TenantID, sha).Scan(&one); err != nil {
				return NotFound(err, "font_file", sha)
			}
		}
		var after int64
		if err := tx.QueryRow(ctx, `SELECT CAST(COALESCE(SUM(size), 0) AS BIGINT) FROM font_files WHERE tenant_id = ?`, row.TenantID).Scan(&after); err != nil {
			return err
		}
		if after > maxTenantBytes {
			return &store.ErrFontQuota{Used: before, Adding: after - before, Limit: maxTenantBytes}
		}
		if _, err := tx.Exec(ctx, `UPDATE font_file_usage SET bytes = ? WHERE tenant_id = ?`, after, row.TenantID); err != nil {
			return err
		}
		var version int
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM font_defs WHERE tenant_id = ? AND name = ?`,
			row.TenantID, row.Name).Scan(&version); err != nil {
			return err
		}
		row.Version = version + 1
		_, err := tx.Exec(ctx, `INSERT INTO font_defs (`+fontDefCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			row.DefID, row.TenantID, row.Name, row.Version, row.ParentDefID, string(row.Definition), row.Description,
			row.ContentSHA256, d.TimeArg(row.CreatedAt), row.CreatedBy, false)
		if IsUniqueViolation(err) {
			return &store.ErrConflict{Kind: "font_def", ID: row.Name}
		}
		return err
	})
	if err != nil {
		var (
			conflict *store.ErrConflict
			quota    *store.ErrFontQuota
			nf       *store.ErrNotFound
		)
		if errors.As(err, &conflict) || errors.As(err, &quota) || errors.As(err, &nf) {
			return store.FontDefRow{}, err
		}
		return store.FontDefRow{}, fmt.Errorf("font_def insert: %w", err)
	}
	return row, nil
}

// FontDefGet returns tenantID's version defID.
func FontDefGet(ctx context.Context, q Querier, tenantID, defID string) (store.FontDefRow, error) {
	out, err := scanFontDef(q.Dialect(), q.QueryRow(ctx,
		`SELECT `+fontDefCols+` FROM font_defs WHERE tenant_id = ? AND def_id = ?`, tenantID, defID))
	if err != nil {
		return store.FontDefRow{}, NotFound(err, "font_def", defID)
	}
	return out, nil
}

// FontDefListByName returns tenantID's versions of name, newest first.
func FontDefListByName(ctx context.Context, q Querier, tenantID, name string) ([]store.FontDefRow, error) {
	return queryFontDefs(ctx, q, `SELECT `+fontDefCols+` FROM font_defs
		WHERE tenant_id = ? AND name = ? ORDER BY version DESC`, tenantID, name)
}

// FontDefListNames summarises tenantID's names.
func FontDefListNames(ctx context.Context, q Querier, tenantID string) ([]store.FontDefNameSummary, error) {
	d := q.Dialect()
	rows, err := q.Query(ctx, `SELECT d.name, COUNT(*), SUM(CASE WHEN d.retired THEN 0 ELSE 1 END), MAX(d.version),
		COALESCE(MAX(a.def_id), ''), COALESCE(MAX(CASE WHEN d.def_id = a.def_id THEN d.version END), 0), MAX(d.created_at)
		FROM font_defs d
		LEFT JOIN font_def_active a ON a.tenant_id = d.tenant_id AND a.name = d.name
		WHERE d.tenant_id = ? GROUP BY d.name ORDER BY d.name`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.FontDefNameSummary
	for rows.Next() {
		var s store.FontDefNameSummary
		if err := rows.Scan(&s.Name, &s.VersionCount, &s.LiveVersionCount, &s.LatestVersion, &s.ActiveDefID, &s.ActiveVersion, d.TimeDest(&s.LastUpdated)); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// FontDefSetActive points (tenantID, name) at defID, a live version of that
// tenant and name; the check and the upsert share one transaction.
func FontDefSetActive(ctx context.Context, db DB, tenantID, name, defID, promotedBy string) error {
	return db.InTx(ctx, func(tx Querier) error {
		row, err := FontDefGet(ctx, tx, tenantID, defID)
		if err != nil {
			return err
		}
		if row.Name != name {
			return fmt.Errorf("font_def %s is %q, not %q", defID, row.Name, name)
		}
		if row.Retired {
			return fmt.Errorf("font_def %s is retired: un-retire it before promoting it", defID)
		}
		_, err = tx.Exec(ctx, `INSERT INTO font_def_active (tenant_id, name, def_id, promoted_at, promoted_by)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (tenant_id, name) DO UPDATE SET def_id = excluded.def_id, promoted_at = excluded.promoted_at,
				promoted_by = excluded.promoted_by`,
			tenantID, name, defID, tx.Dialect().TimeArg(time.Now().UTC()), promotedBy)
		return err
	})
}

// FontDefGetActive is the version (tenantID, name) points at.
func FontDefGetActive(ctx context.Context, q Querier, tenantID, name string) (store.FontDefRow, error) {
	out, err := scanFontDef(q.Dialect(), q.QueryRow(ctx, `SELECT `+fontDefColsD+`
		FROM font_def_active a
		JOIN font_defs d ON d.def_id = a.def_id AND d.tenant_id = a.tenant_id
		WHERE a.tenant_id = ? AND a.name = ?`, tenantID, name))
	if err != nil {
		return store.FontDefRow{}, NotFound(err, "font_def", name)
	}
	return out, nil
}

// FontDefSetRetired sets defID's flag; retiring the active version also drops
// its pointer.
func FontDefSetRetired(ctx context.Context, db DB, tenantID, defID string, retired bool) error {
	return db.InTx(ctx, func(tx Querier) error {
		n, err := tx.Exec(ctx, `UPDATE font_defs SET retired = ? WHERE tenant_id = ? AND def_id = ?`, retired, tenantID, defID)
		if err != nil {
			return err
		}
		if n == 0 {
			return &store.ErrNotFound{Kind: "font_def", ID: defID}
		}
		if !retired {
			return nil
		}
		_, err = tx.Exec(ctx, `DELETE FROM font_def_active WHERE tenant_id = ? AND def_id = ?`, tenantID, defID)
		return err
	})
}

// FontFileGet is tenantID's face file sha256, bytes included.
func FontFileGet(ctx context.Context, q Querier, tenantID, sha256 string) (store.FontFile, error) {
	out := store.FontFile{TenantID: tenantID, SHA256: sha256}
	err := q.QueryRow(ctx, `SELECT size, data, created_at FROM font_files WHERE tenant_id = ? AND sha256 = ?`, tenantID, sha256).
		Scan(&out.Size, &out.Data, q.Dialect().TimeDest(&out.CreatedAt))
	if err != nil {
		return store.FontFile{}, NotFound(err, "font_file", sha256)
	}
	return out, nil
}

// FontFileUsage is the bytes of font files tenantID stores.
func FontFileUsage(ctx context.Context, q Querier, tenantID string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT CAST(COALESCE(SUM(size), 0) AS BIGINT) FROM font_files WHERE tenant_id = ?`, tenantID).Scan(&n)
	return n, err
}
