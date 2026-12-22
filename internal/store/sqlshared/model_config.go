package sqlshared

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ModelConfig* implements store.ModelConfigStore for both stores (RFC IU).
// The documents are kept as text on both backends: they are read whole, and a
// jsonb column would reorder what an operator reads back.

const modelConfigCols = `scope, tenant_id, revision, body, action, created_by, created_at`

func scanModelConfig(d Dialect, sc Row) (store.ModelConfigRow, error) {
	var r store.ModelConfigRow
	err := sc.Scan(&r.Scope, &r.TenantID, &r.Revision, &r.Body, &r.Action, &r.CreatedBy, d.TimeDest(&r.CreatedAt))
	r.CreatedAt = r.CreatedAt.UTC()
	return r, err
}

func modelConfigID(scope, tenantID string) string { return scope + "/" + tenantID }

// ModelConfigAppend checks base and inserts in one statement; two writers that
// both saw base meet at the primary key, so one of them is told.
func ModelConfigAppend(ctx context.Context, q Querier, row store.ModelConfigRow, base int64) (store.ModelConfigRow, error) {
	switch {
	case row.Scope != store.ModelConfigDeployment && row.Scope != store.ModelConfigTenant:
		return store.ModelConfigRow{}, fmt.Errorf("model_config: unknown scope %q", row.Scope)
	case row.Scope == store.ModelConfigDeployment && row.TenantID != "":
		return store.ModelConfigRow{}, fmt.Errorf("model_config: the deployment's layer has no tenant")
	case row.Body == "" || base < 0:
		return store.ModelConfigRow{}, fmt.Errorf("model_config: a body and a base revision are required")
	}
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now()
	}
	// Postgres keeps microseconds: the row returned is the row read later.
	row.CreatedAt = row.CreatedAt.UTC().Truncate(time.Microsecond)
	row.Revision = base + 1
	conflict := &store.ErrConflict{Kind: "model_config", ID: modelConfigID(row.Scope, row.TenantID)}
	n, err := q.Exec(ctx, `INSERT INTO model_config_revisions (`+modelConfigCols+`)
		SELECT CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS BIGINT), CAST(? AS TEXT), CAST(? AS TEXT), CAST(? AS TEXT), `+timeCast(q.Dialect())+`
		WHERE COALESCE((SELECT MAX(revision) FROM model_config_revisions WHERE scope = ? AND tenant_id = ?), 0) = CAST(? AS BIGINT)`,
		row.Scope, row.TenantID, row.Revision, row.Body, row.Action, row.CreatedBy, q.Dialect().TimeArg(row.CreatedAt),
		row.Scope, row.TenantID, base)
	if IsUniqueViolation(err) || err == nil && n == 0 {
		return store.ModelConfigRow{}, conflict
	}
	if err != nil {
		return store.ModelConfigRow{}, fmt.Errorf("model_config append: %w", err)
	}
	// Its own statement: a failure here leaves one revision too many, which
	// the next change drops.
	if _, err := q.Exec(ctx, `DELETE FROM model_config_revisions WHERE scope = ? AND tenant_id = ? AND revision <= ?`,
		row.Scope, row.TenantID, row.Revision-store.ModelConfigKeep); err != nil {
		return row, nil //nolint:nilerr // the change itself is stored
	}
	return row, nil
}

// timeCast is the placeholder of a time in a SELECT list, where Postgres does
// not infer the parameter's type from the column.
func timeCast(d Dialect) string {
	if d == Postgres {
		return "CAST(? AS TIMESTAMPTZ)"
	}
	return "?"
}

func ModelConfigGet(ctx context.Context, q Querier, scope, tenantID string, revision int64) (store.ModelConfigRow, error) {
	query, args := `SELECT `+modelConfigCols+` FROM model_config_revisions WHERE scope = ? AND tenant_id = ?`, []any{scope, tenantID}
	id := modelConfigID(scope, tenantID)
	if revision > 0 {
		query, args, id = query+` AND revision = ?`, append(args, revision), id+"@"+strconv.FormatInt(revision, 10)
	}
	r, err := scanModelConfig(q.Dialect(), q.QueryRow(ctx, query+` ORDER BY revision DESC LIMIT 1`, args...))
	if err != nil {
		return store.ModelConfigRow{}, NotFound(err, "model_config", id)
	}
	return r, nil
}

func ModelConfigCurrent(ctx context.Context, q Querier) ([]store.ModelConfigRow, error) {
	return modelConfigRows(ctx, q, `SELECT `+modelConfigCols+` FROM model_config_revisions r
		WHERE revision = (SELECT MAX(m.revision) FROM model_config_revisions m WHERE m.scope = r.scope AND m.tenant_id = r.tenant_id)
		ORDER BY scope, tenant_id`)
}

func ModelConfigRevisions(ctx context.Context, q Querier, scope, tenantID string) ([]store.ModelConfigRow, error) {
	return modelConfigRows(ctx, q, `SELECT `+modelConfigCols+` FROM model_config_revisions
		WHERE scope = ? AND tenant_id = ? ORDER BY revision DESC`, scope, tenantID)
}

func modelConfigRows(ctx context.Context, q Querier, query string, args ...any) ([]store.ModelConfigRow, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("model_config list: %w", err)
	}
	defer rows.Close()
	out := []store.ModelConfigRow{}
	for rows.Next() {
		r, err := scanModelConfig(q.Dialect(), rows)
		if err != nil {
			return nil, fmt.Errorf("model_config list: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const modelConfigPolicyCols = `tenant_id, body, updated_by, updated_at`

func scanModelConfigPolicy(d Dialect, sc Row) (store.ModelConfigPolicyRow, error) {
	var r store.ModelConfigPolicyRow
	err := sc.Scan(&r.TenantID, &r.Body, &r.UpdatedBy, d.TimeDest(&r.UpdatedAt))
	r.UpdatedAt = r.UpdatedAt.UTC()
	return r, err
}

func ModelConfigPolicyList(ctx context.Context, q Querier) ([]store.ModelConfigPolicyRow, error) {
	rows, err := q.Query(ctx, `SELECT `+modelConfigPolicyCols+` FROM model_config_policies ORDER BY tenant_id`)
	if err != nil {
		return nil, fmt.Errorf("model_config_policy list: %w", err)
	}
	defer rows.Close()
	out := []store.ModelConfigPolicyRow{}
	for rows.Next() {
		r, err := scanModelConfigPolicy(q.Dialect(), rows)
		if err != nil {
			return nil, fmt.Errorf("model_config_policy list: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func ModelConfigPolicyGet(ctx context.Context, q Querier, tenantID string) (store.ModelConfigPolicyRow, error) {
	r, err := scanModelConfigPolicy(q.Dialect(), q.QueryRow(ctx,
		`SELECT `+modelConfigPolicyCols+` FROM model_config_policies WHERE tenant_id = ?`, tenantID))
	if err != nil {
		return store.ModelConfigPolicyRow{}, NotFound(err, "model_config_policy", tenantID)
	}
	return r, nil
}

func ModelConfigPolicyPut(ctx context.Context, q Querier, row store.ModelConfigPolicyRow) error {
	if row.Body == "" {
		return fmt.Errorf("model_config_policy: a body is required")
	}
	if row.UpdatedAt.IsZero() {
		row.UpdatedAt = time.Now()
	}
	if _, err := q.Exec(ctx, `INSERT INTO model_config_policies (`+modelConfigPolicyCols+`) VALUES (?, ?, ?, ?)
		ON CONFLICT (tenant_id) DO UPDATE SET body = excluded.body, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
		row.TenantID, row.Body, row.UpdatedBy, q.Dialect().TimeArg(row.UpdatedAt.UTC())); err != nil {
		return fmt.Errorf("model_config_policy put: %w", err)
	}
	return nil
}

func ModelConfigPolicyDelete(ctx context.Context, q Querier, tenantID string) (bool, error) {
	n, err := q.Exec(ctx, `DELETE FROM model_config_policies WHERE tenant_id = ?`, tenantID)
	if err != nil {
		return false, fmt.Errorf("model_config_policy delete: %w", err)
	}
	return n > 0, nil
}
