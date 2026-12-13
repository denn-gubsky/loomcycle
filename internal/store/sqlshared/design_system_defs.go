package sqlshared

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// DesignSystemDef* implements store.DesignSystemDefStore for both stores (RFC
// HM Amendment 4 §A4.9): a tenant's stored FluidUI design systems. Every read
// matches the tenant in the query, so no path returns another tenant's row.

const designSystemDefCols = `def_id, tenant_id, name, version, parent_def_id, definition, description,
	content_sha256, created_at, created_by_agent_id, created_by_run_id, retired`

// designSystemDefColsD is designSystemDefCols read through the alias d.
const designSystemDefColsD = `d.def_id, d.tenant_id, d.name, d.version, d.parent_def_id, d.definition, d.description,
	d.content_sha256, d.created_at, d.created_by_agent_id, d.created_by_run_id, d.retired`

func scanDesignSystemDef(d Dialect, r Row) (store.DesignSystemDefRow, error) {
	var (
		out store.DesignSystemDefRow
		def string
	)
	err := r.Scan(&out.DefID, &out.TenantID, &out.Name, &out.Version, &out.ParentDefID, &def, &out.Description,
		&out.ContentSHA256, d.TimeDest(&out.CreatedAt), &out.CreatedByAgentID, &out.CreatedByRunID, &out.Retired)
	out.Definition = []byte(def)
	return out, err
}

func queryDesignSystemDefs(ctx context.Context, q Querier, query string, args ...any) ([]store.DesignSystemDefRow, error) {
	d := q.Dialect()
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.DesignSystemDefRow
	for rows.Next() {
		r, err := scanDesignSystemDef(d, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DesignSystemDefCreate appends the next version of (tenant, name). The read
// of the newest version and the insert share one transaction, and UNIQUE
// (tenant_id, name, version) refuses the loser of two creates racing to the
// same version.
func DesignSystemDefCreate(ctx context.Context, db DB, row store.DesignSystemDefRow) (store.DesignSystemDefRow, error) {
	if row.DefID == "" || row.Name == "" || len(row.Definition) == 0 || row.ContentSHA256 == "" {
		return store.DesignSystemDefRow{}, errors.New("design_system_def: def_id, name, definition and content_sha256 are required")
	}
	row.CreatedAt = time.Now().UTC()
	row.Retired = false
	err := db.InTx(ctx, func(tx Querier) error {
		var version int
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM design_system_defs WHERE tenant_id = ? AND name = ?`,
			row.TenantID, row.Name).Scan(&version); err != nil {
			return err
		}
		row.Version = version + 1
		_, err := tx.Exec(ctx, `INSERT INTO design_system_defs (`+designSystemDefCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			row.DefID, row.TenantID, row.Name, row.Version, row.ParentDefID, string(row.Definition), row.Description,
			row.ContentSHA256, tx.Dialect().TimeArg(row.CreatedAt), row.CreatedByAgentID, row.CreatedByRunID, false)
		if IsUniqueViolation(err) {
			return &store.ErrConflict{Kind: "design_system_def", ID: row.Name}
		}
		return err
	})
	if err != nil {
		var conflict *store.ErrConflict
		if errors.As(err, &conflict) {
			return store.DesignSystemDefRow{}, err
		}
		return store.DesignSystemDefRow{}, fmt.Errorf("design_system_def insert: %w", err)
	}
	return row, nil
}

// DesignSystemDefGet returns tenantID's version defID.
func DesignSystemDefGet(ctx context.Context, q Querier, tenantID, defID string) (store.DesignSystemDefRow, error) {
	out, err := scanDesignSystemDef(q.Dialect(), q.QueryRow(ctx,
		`SELECT `+designSystemDefCols+` FROM design_system_defs WHERE tenant_id = ? AND def_id = ?`, tenantID, defID))
	if err != nil {
		return store.DesignSystemDefRow{}, NotFound(err, "design_system_def", defID)
	}
	return out, nil
}

// DesignSystemDefListByName returns tenantID's versions of name, newest first.
func DesignSystemDefListByName(ctx context.Context, q Querier, tenantID, name string) ([]store.DesignSystemDefRow, error) {
	return queryDesignSystemDefs(ctx, q, `SELECT `+designSystemDefCols+` FROM design_system_defs
		WHERE tenant_id = ? AND name = ? ORDER BY version DESC`, tenantID, name)
}

// DesignSystemDefListNames summarises tenantID's names.
func DesignSystemDefListNames(ctx context.Context, q Querier, tenantID string) ([]store.DesignSystemDefNameSummary, error) {
	d := q.Dialect()
	rows, err := q.Query(ctx, `SELECT d.name, COUNT(*), SUM(CASE WHEN d.retired THEN 0 ELSE 1 END), MAX(d.version),
		COALESCE(MAX(a.def_id), ''), COALESCE(MAX(CASE WHEN d.def_id = a.def_id THEN d.version END), 0), MAX(d.created_at)
		FROM design_system_defs d
		LEFT JOIN design_system_def_active a ON a.tenant_id = d.tenant_id AND a.name = d.name
		WHERE d.tenant_id = ? GROUP BY d.name ORDER BY d.name`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.DesignSystemDefNameSummary
	for rows.Next() {
		var s store.DesignSystemDefNameSummary
		if err := rows.Scan(&s.Name, &s.VersionCount, &s.LiveVersionCount, &s.LatestVersion, &s.ActiveDefID, &s.ActiveVersion, d.TimeDest(&s.LastUpdated)); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// DesignSystemDefSetActive points (tenantID, name) at defID, which must be a
// live version of that tenant and name. The check and the upsert share one
// transaction, so a retire cannot slip between them.
func DesignSystemDefSetActive(ctx context.Context, db DB, tenantID, name, defID, promotedBy string) error {
	return db.InTx(ctx, func(tx Querier) error {
		row, err := DesignSystemDefGet(ctx, tx, tenantID, defID)
		if err != nil {
			return err
		}
		if row.Name != name {
			return fmt.Errorf("design_system_def %s is %q, not %q", defID, row.Name, name)
		}
		if row.Retired {
			return fmt.Errorf("design_system_def %s is retired: un-retire it before promoting it", defID)
		}
		_, err = tx.Exec(ctx, `INSERT INTO design_system_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (tenant_id, name) DO UPDATE SET def_id = excluded.def_id, promoted_at = excluded.promoted_at,
				promoted_by_agent_id = excluded.promoted_by_agent_id`,
			tenantID, name, defID, tx.Dialect().TimeArg(time.Now().UTC()), promotedBy)
		return err
	})
}

// DesignSystemDefGetActive is the version (tenantID, name) points at.
func DesignSystemDefGetActive(ctx context.Context, q Querier, tenantID, name string) (store.DesignSystemDefRow, error) {
	out, err := scanDesignSystemDef(q.Dialect(), q.QueryRow(ctx, `SELECT `+designSystemDefColsD+`
		FROM design_system_def_active a
		JOIN design_system_defs d ON d.def_id = a.def_id AND d.tenant_id = a.tenant_id
		WHERE a.tenant_id = ? AND a.name = ?`, tenantID, name))
	if err != nil {
		return store.DesignSystemDefRow{}, NotFound(err, "design_system_def", name)
	}
	return out, nil
}

// DesignSystemDefListActive is every active version of tenantID, by name.
func DesignSystemDefListActive(ctx context.Context, q Querier, tenantID string) ([]store.DesignSystemDefRow, error) {
	return queryDesignSystemDefs(ctx, q, `SELECT `+designSystemDefColsD+`
		FROM design_system_def_active a
		JOIN design_system_defs d ON d.def_id = a.def_id AND d.tenant_id = a.tenant_id
		WHERE a.tenant_id = ? ORDER BY a.name`, tenantID)
}

// DesignSystemDefSetRetired sets defID's flag; retiring the active version
// also drops its pointer.
func DesignSystemDefSetRetired(ctx context.Context, db DB, tenantID, defID string, retired bool) error {
	return db.InTx(ctx, func(tx Querier) error {
		n, err := tx.Exec(ctx, `UPDATE design_system_defs SET retired = ? WHERE tenant_id = ? AND def_id = ?`, retired, tenantID, defID)
		if err != nil {
			return err
		}
		if n == 0 {
			return &store.ErrNotFound{Kind: "design_system_def", ID: defID}
		}
		if !retired {
			return nil
		}
		_, err = tx.Exec(ctx, `DELETE FROM design_system_def_active WHERE tenant_id = ? AND def_id = ?`, tenantID, defID)
		return err
	})
}

// SnapshotReadDesignSystemDefs reads every tenant's versions, in a stable
// order.
func SnapshotReadDesignSystemDefs(ctx context.Context, q Querier) ([]store.DesignSystemDefRow, error) {
	return queryDesignSystemDefs(ctx, q, `SELECT `+designSystemDefCols+` FROM design_system_defs ORDER BY tenant_id, name, version`)
}

// SnapshotReadDesignSystemDefActive reads every tenant's pointers.
func SnapshotReadDesignSystemDefActive(ctx context.Context, q Querier) ([]store.DesignSystemDefActiveEntry, error) {
	d := q.Dialect()
	rows, err := q.Query(ctx, `SELECT tenant_id, name, def_id, promoted_at, promoted_by_agent_id
		FROM design_system_def_active ORDER BY tenant_id, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.DesignSystemDefActiveEntry
	for rows.Next() {
		var e store.DesignSystemDefActiveEntry
		if err := rows.Scan(&e.TenantID, &e.Name, &e.DefID, d.TimeDest(&e.PromotedAt), &e.PromotedByAgentID); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotRestoreDesignSystemDef inserts row as captured; false when the
// target already holds its def_id or its (tenant, name, version).
func SnapshotRestoreDesignSystemDef(ctx context.Context, q Querier, row store.DesignSystemDefRow) (bool, error) {
	if row.DefID == "" || row.Name == "" || len(row.Definition) == 0 || row.ContentSHA256 == "" || row.Version < 1 {
		return false, errors.New("design_system_def restore: def_id, name, version, definition and content_sha256 are required")
	}
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now().UTC()
	}
	n, err := q.Exec(ctx, `INSERT INTO design_system_defs (`+designSystemDefCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING`,
		row.DefID, row.TenantID, row.Name, row.Version, row.ParentDefID, string(row.Definition), row.Description,
		row.ContentSHA256, q.Dialect().TimeArg(row.CreatedAt), row.CreatedByAgentID, row.CreatedByRunID, row.Retired)
	if err != nil {
		return false, fmt.Errorf("design_system_def restore: %w", err)
	}
	return n > 0, nil
}

// SnapshotRestoreDesignSystemDefActive inserts a pointer the target lacks,
// when its version is there, of the same tenant and name, and live.
func SnapshotRestoreDesignSystemDefActive(ctx context.Context, q Querier, e store.DesignSystemDefActiveEntry) (bool, error) {
	if e.PromotedAt.IsZero() {
		e.PromotedAt = time.Now().UTC()
	}
	n, err := q.Exec(ctx, `INSERT INTO design_system_def_active (tenant_id, name, def_id, promoted_at, promoted_by_agent_id)
		SELECT ?, ?, ?, ?, ? WHERE EXISTS (
			SELECT 1 FROM design_system_defs WHERE def_id = ? AND tenant_id = ? AND name = ? AND NOT retired)
		ON CONFLICT DO NOTHING`,
		e.TenantID, e.Name, e.DefID, q.Dialect().TimeArg(e.PromotedAt), e.PromotedByAgentID, e.DefID, e.TenantID, e.Name)
	if err != nil {
		return false, fmt.Errorf("design_system_def_active restore: %w", err)
	}
	return n > 0, nil
}
