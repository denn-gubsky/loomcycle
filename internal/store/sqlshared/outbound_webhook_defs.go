package sqlshared

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// OutboundWebhookDef* implements store.OutboundWebhookDefStore for both stores
// (RFC HX §3.3): outbound webhooks owned at tenant level or at one user's
// level. Every read matches the tenant in the query, so no path returns
// another tenant's row; the key is (tenant_id, scope, scope_id, name).

const outboundWebhookDefCols = `def_id, tenant_id, scope, scope_id, name, version, parent_def_id, definition, description,
	content_sha256, created_at, created_by, retired`

// outboundWebhookDefColsD is outboundWebhookDefCols read through the alias d.
const outboundWebhookDefColsD = `d.def_id, d.tenant_id, d.scope, d.scope_id, d.name, d.version, d.parent_def_id, d.definition, d.description,
	d.content_sha256, d.created_at, d.created_by, d.retired`

// outboundWebhookActiveJoin reads the version a pointer names, of the
// pointer's own tenant, level and name.
const outboundWebhookActiveJoin = ` FROM outbound_webhook_def_active a
	JOIN outbound_webhook_defs d ON d.def_id = a.def_id AND d.tenant_id = a.tenant_id
		AND d.scope = a.scope AND d.scope_id = a.scope_id AND d.name = a.name`

func scanOutboundWebhookDef(d Dialect, r Row) (store.OutboundWebhookDefRow, error) {
	var (
		out store.OutboundWebhookDefRow
		def string
	)
	err := r.Scan(&out.DefID, &out.TenantID, &out.Scope, &out.ScopeID, &out.Name, &out.Version, &out.ParentDefID, &def,
		&out.Description, &out.ContentSHA256, d.TimeDest(&out.CreatedAt), &out.CreatedBy, &out.Retired)
	out.Definition = []byte(def)
	return out, err
}

func queryOutboundWebhookDefs(ctx context.Context, q Querier, query string, args ...any) ([]store.OutboundWebhookDefRow, error) {
	d := q.Dialect()
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.OutboundWebhookDefRow
	for rows.Next() {
		r, err := scanOutboundWebhookDef(d, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func validOutboundWebhookKey(k store.OutboundWebhookKey) error {
	if k.Name == "" {
		return errors.New("outbound_webhook_def: name is required")
	}
	return store.ValidateOutboundWebhookScope(k.Scope, k.ScopeID)
}

// OutboundWebhookDefCreate appends the next version of row's key. The read of
// the newest version and the insert share one transaction, and UNIQUE
// (tenant_id, scope, scope_id, name, version) refuses the loser of two creates
// racing to the same version.
func OutboundWebhookDefCreate(ctx context.Context, db DB, row store.OutboundWebhookDefRow) (store.OutboundWebhookDefRow, error) {
	if err := validOutboundWebhookKey(row.Key()); err != nil {
		return store.OutboundWebhookDefRow{}, err
	}
	if row.DefID == "" || len(row.Definition) == 0 || row.ContentSHA256 == "" {
		return store.OutboundWebhookDefRow{}, errors.New("outbound_webhook_def: def_id, definition and content_sha256 are required")
	}
	row.CreatedAt = time.Now().UTC()
	row.Retired = false
	err := db.InTx(ctx, func(tx Querier) error {
		var version int
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM outbound_webhook_defs
			WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND name = ?`,
			row.TenantID, row.Scope, row.ScopeID, row.Name).Scan(&version); err != nil {
			return err
		}
		row.Version = version + 1
		_, err := tx.Exec(ctx, `INSERT INTO outbound_webhook_defs (`+outboundWebhookDefCols+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			row.DefID, row.TenantID, row.Scope, row.ScopeID, row.Name, row.Version, row.ParentDefID, string(row.Definition),
			row.Description, row.ContentSHA256, tx.Dialect().TimeArg(row.CreatedAt), row.CreatedBy, false)
		if IsUniqueViolation(err) {
			return &store.ErrConflict{Kind: "outbound_webhook_def", ID: row.Name}
		}
		return err
	})
	if err != nil {
		var conflict *store.ErrConflict
		if errors.As(err, &conflict) {
			return store.OutboundWebhookDefRow{}, err
		}
		return store.OutboundWebhookDefRow{}, fmt.Errorf("outbound_webhook_def insert: %w", err)
	}
	return row, nil
}

// OutboundWebhookDefGet returns tenantID's version defID.
func OutboundWebhookDefGet(ctx context.Context, q Querier, tenantID, defID string) (store.OutboundWebhookDefRow, error) {
	out, err := scanOutboundWebhookDef(q.Dialect(), q.QueryRow(ctx,
		`SELECT `+outboundWebhookDefCols+` FROM outbound_webhook_defs WHERE tenant_id = ? AND def_id = ?`, tenantID, defID))
	if err != nil {
		return store.OutboundWebhookDefRow{}, NotFound(err, "outbound_webhook_def", defID)
	}
	return out, nil
}

// OutboundWebhookDefListByName returns key's versions, newest first.
func OutboundWebhookDefListByName(ctx context.Context, q Querier, key store.OutboundWebhookKey) ([]store.OutboundWebhookDefRow, error) {
	if err := validOutboundWebhookKey(key); err != nil {
		return nil, err
	}
	return queryOutboundWebhookDefs(ctx, q, `SELECT `+outboundWebhookDefCols+` FROM outbound_webhook_defs
		WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND name = ? ORDER BY version DESC`,
		key.TenantID, key.Scope, key.ScopeID, key.Name)
}

// OutboundWebhookDefListNames summarises the names at one level of tenantID.
func OutboundWebhookDefListNames(ctx context.Context, q Querier, tenantID, scope, scopeID string) ([]store.OutboundWebhookDefNameSummary, error) {
	if err := store.ValidateOutboundWebhookScope(scope, scopeID); err != nil {
		return nil, err
	}
	d := q.Dialect()
	rows, err := q.Query(ctx, `SELECT d.name, COUNT(*), SUM(CASE WHEN d.retired THEN 0 ELSE 1 END), MAX(d.version),
		COALESCE(MAX(a.def_id), ''), MAX(d.created_at)
		FROM outbound_webhook_defs d
		LEFT JOIN outbound_webhook_def_active a ON a.tenant_id = d.tenant_id AND a.scope = d.scope
			AND a.scope_id = d.scope_id AND a.name = d.name
		WHERE d.tenant_id = ? AND d.scope = ? AND d.scope_id = ? GROUP BY d.name ORDER BY d.name`, tenantID, scope, scopeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.OutboundWebhookDefNameSummary
	for rows.Next() {
		var s store.OutboundWebhookDefNameSummary
		if err := rows.Scan(&s.Name, &s.VersionCount, &s.LiveVersionCount, &s.LatestVersion, &s.ActiveDefID, d.TimeDest(&s.LastUpdated)); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// OutboundWebhookDefSetActive points key at defID, which must be a live
// version of that exact key. The check and the upsert share one transaction,
// so a retire or delete cannot slip between them.
func OutboundWebhookDefSetActive(ctx context.Context, db DB, key store.OutboundWebhookKey, defID, promotedBy string) error {
	if err := validOutboundWebhookKey(key); err != nil {
		return err
	}
	return db.InTx(ctx, func(tx Querier) error {
		row, err := OutboundWebhookDefGet(ctx, tx, key.TenantID, defID)
		if err != nil {
			return err
		}
		if row.Key() != key {
			return fmt.Errorf("outbound_webhook_def %s is %s %q/%q, not %s %q/%q",
				defID, row.Scope, row.ScopeID, row.Name, key.Scope, key.ScopeID, key.Name)
		}
		if row.Retired {
			return fmt.Errorf("outbound_webhook_def %s is retired: un-retire it before promoting it", defID)
		}
		_, err = tx.Exec(ctx, `INSERT INTO outbound_webhook_def_active (tenant_id, scope, scope_id, name, def_id, promoted_at, promoted_by)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (tenant_id, scope, scope_id, name) DO UPDATE SET def_id = excluded.def_id,
				promoted_at = excluded.promoted_at, promoted_by = excluded.promoted_by`,
			key.TenantID, key.Scope, key.ScopeID, key.Name, defID, tx.Dialect().TimeArg(time.Now().UTC()), promotedBy)
		return err
	})
}

// OutboundWebhookDefGetActive is the version key points at.
func OutboundWebhookDefGetActive(ctx context.Context, q Querier, key store.OutboundWebhookKey) (store.OutboundWebhookDefRow, error) {
	if err := validOutboundWebhookKey(key); err != nil {
		return store.OutboundWebhookDefRow{}, err
	}
	out, err := scanOutboundWebhookDef(q.Dialect(), q.QueryRow(ctx, `SELECT `+outboundWebhookDefColsD+outboundWebhookActiveJoin+`
		WHERE a.tenant_id = ? AND a.scope = ? AND a.scope_id = ? AND a.name = ?`,
		key.TenantID, key.Scope, key.ScopeID, key.Name))
	if err != nil {
		return store.OutboundWebhookDefRow{}, NotFound(err, "outbound_webhook_def", key.Name)
	}
	return out, nil
}

// OutboundWebhookDefListActive is every active version at one level of
// tenantID, by name.
func OutboundWebhookDefListActive(ctx context.Context, q Querier, tenantID, scope, scopeID string) ([]store.OutboundWebhookDefRow, error) {
	if err := store.ValidateOutboundWebhookScope(scope, scopeID); err != nil {
		return nil, err
	}
	return queryOutboundWebhookDefs(ctx, q, `SELECT `+outboundWebhookDefColsD+outboundWebhookActiveJoin+`
		WHERE a.tenant_id = ? AND a.scope = ? AND a.scope_id = ? ORDER BY a.name`, tenantID, scope, scopeID)
}

// OutboundWebhookDefSetRetired sets defID's flag; retiring the active version
// also drops its pointer.
func OutboundWebhookDefSetRetired(ctx context.Context, db DB, tenantID, defID string, retired bool) error {
	return db.InTx(ctx, func(tx Querier) error {
		n, err := tx.Exec(ctx, `UPDATE outbound_webhook_defs SET retired = ? WHERE tenant_id = ? AND def_id = ?`, retired, tenantID, defID)
		if err != nil {
			return err
		}
		if n == 0 {
			return &store.ErrNotFound{Kind: "outbound_webhook_def", ID: defID}
		}
		if !retired {
			return nil
		}
		_, err = tx.Exec(ctx, `DELETE FROM outbound_webhook_def_active WHERE tenant_id = ? AND def_id = ?`, tenantID, defID)
		return err
	})
}

// OutboundWebhookDefDelete removes one version and, in the same transaction,
// a pointer at it.
func OutboundWebhookDefDelete(ctx context.Context, db DB, tenantID, defID string) (bool, error) {
	var deleted bool
	err := db.InTx(ctx, func(tx Querier) error {
		if _, err := tx.Exec(ctx, `DELETE FROM outbound_webhook_def_active WHERE tenant_id = ? AND def_id = ?`, tenantID, defID); err != nil {
			return err
		}
		n, err := tx.Exec(ctx, `DELETE FROM outbound_webhook_defs WHERE tenant_id = ? AND def_id = ?`, tenantID, defID)
		deleted = n > 0
		return err
	})
	if err != nil {
		return false, fmt.Errorf("outbound_webhook_def delete: %w", err)
	}
	return deleted, nil
}

// OutboundWebhookDefResolve reads the user level first, then the tenant level
// (RFC HX D2). A retired row is skipped even if a pointer still names it: no
// write path leaves one, but the run-time read must not depend on that.
func OutboundWebhookDefResolve(ctx context.Context, q Querier, tenantID, userID, name string) (store.OutboundWebhookDefRow, error) {
	if name == "" {
		return store.OutboundWebhookDefRow{}, errors.New("outbound_webhook_def: name is required")
	}
	levels := []store.OutboundWebhookKey{{TenantID: tenantID, Scope: store.OutboundWebhookScopeTenant, Name: name}}
	if userID != "" {
		levels = append([]store.OutboundWebhookKey{{TenantID: tenantID, Scope: store.OutboundWebhookScopeUser, ScopeID: userID, Name: name}}, levels...)
	}
	for _, k := range levels {
		out, err := scanOutboundWebhookDef(q.Dialect(), q.QueryRow(ctx, `SELECT `+outboundWebhookDefColsD+outboundWebhookActiveJoin+`
			WHERE a.tenant_id = ? AND a.scope = ? AND a.scope_id = ? AND a.name = ? AND NOT d.retired`,
			k.TenantID, k.Scope, k.ScopeID, k.Name))
		if err == nil {
			return out, nil
		}
		if !IsNoRows(err) {
			return store.OutboundWebhookDefRow{}, err
		}
	}
	return store.OutboundWebhookDefRow{}, &store.ErrNotFound{Kind: "outbound_webhook_def", ID: name}
}

// SnapshotReadOutboundWebhookDefs reads every tenant's versions, in a stable
// order.
func SnapshotReadOutboundWebhookDefs(ctx context.Context, q Querier) ([]store.OutboundWebhookDefRow, error) {
	return queryOutboundWebhookDefs(ctx, q, `SELECT `+outboundWebhookDefCols+` FROM outbound_webhook_defs
		ORDER BY tenant_id, scope, scope_id, name, version`)
}

// SnapshotReadOutboundWebhookDefActive reads every tenant's pointers.
func SnapshotReadOutboundWebhookDefActive(ctx context.Context, q Querier) ([]store.OutboundWebhookDefActiveEntry, error) {
	d := q.Dialect()
	rows, err := q.Query(ctx, `SELECT tenant_id, scope, scope_id, name, def_id, promoted_at, promoted_by
		FROM outbound_webhook_def_active ORDER BY tenant_id, scope, scope_id, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.OutboundWebhookDefActiveEntry
	for rows.Next() {
		var e store.OutboundWebhookDefActiveEntry
		if err := rows.Scan(&e.TenantID, &e.Scope, &e.ScopeID, &e.Name, &e.DefID, d.TimeDest(&e.PromotedAt), &e.PromotedBy); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotRestoreOutboundWebhookDef inserts row as captured; false when the
// target already holds its def_id or its (key, version).
func SnapshotRestoreOutboundWebhookDef(ctx context.Context, q Querier, row store.OutboundWebhookDefRow) (bool, error) {
	if err := validOutboundWebhookKey(row.Key()); err != nil {
		return false, err
	}
	if row.DefID == "" || len(row.Definition) == 0 || row.ContentSHA256 == "" || row.Version < 1 {
		return false, errors.New("outbound_webhook_def restore: def_id, version, definition and content_sha256 are required")
	}
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now().UTC()
	}
	n, err := q.Exec(ctx, `INSERT INTO outbound_webhook_defs (`+outboundWebhookDefCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING`,
		row.DefID, row.TenantID, row.Scope, row.ScopeID, row.Name, row.Version, row.ParentDefID, string(row.Definition),
		row.Description, row.ContentSHA256, q.Dialect().TimeArg(row.CreatedAt), row.CreatedBy, row.Retired)
	if err != nil {
		return false, fmt.Errorf("outbound_webhook_def restore: %w", err)
	}
	return n > 0, nil
}

// SnapshotRestoreOutboundWebhookDefActive inserts a pointer the target lacks,
// when its version is there, of the same key, and live.
func SnapshotRestoreOutboundWebhookDefActive(ctx context.Context, q Querier, e store.OutboundWebhookDefActiveEntry) (bool, error) {
	if err := validOutboundWebhookKey(store.OutboundWebhookKey{TenantID: e.TenantID, Scope: e.Scope, ScopeID: e.ScopeID, Name: e.Name}); err != nil {
		return false, err
	}
	if e.PromotedAt.IsZero() {
		e.PromotedAt = time.Now().UTC()
	}
	n, err := q.Exec(ctx, `INSERT INTO outbound_webhook_def_active (tenant_id, scope, scope_id, name, def_id, promoted_at, promoted_by)
		SELECT ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (
			SELECT 1 FROM outbound_webhook_defs WHERE def_id = ? AND tenant_id = ? AND scope = ? AND scope_id = ? AND name = ?
				AND NOT retired)
		ON CONFLICT DO NOTHING`,
		e.TenantID, e.Scope, e.ScopeID, e.Name, e.DefID, q.Dialect().TimeArg(e.PromotedAt), e.PromotedBy,
		e.DefID, e.TenantID, e.Scope, e.ScopeID, e.Name)
	if err != nil {
		return false, fmt.Errorf("outbound_webhook_def_active restore: %w", err)
	}
	return n > 0, nil
}
