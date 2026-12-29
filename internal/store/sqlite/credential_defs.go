package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// CredentialDef* implements the RFC AR secure credential store on SQLite. Flat
// (tenant_id, scope, scope_id, name) table; `definition` holds only sealed
// ciphertext (inline backend) or an external-backend pointer — never a
// plaintext secret. See internal/store/store.go for the contract.

func (s *Store) CredentialDefPut(ctx context.Context, row credentialdef.Row) (credentialdef.Row, error) {
	now := time.Now()
	var expires sql.NullInt64
	if row.ExpiresAt != nil {
		expires = sql.NullInt64{Int64: row.ExpiresAt.UnixNano(), Valid: true}
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO credential_defs (tenant_id, scope, scope_id, name, backend, definition, expires_at, placed_by, lend_to, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(tenant_id, scope, scope_id, name) DO UPDATE SET
		     backend    = excluded.backend,
		     definition = excluded.definition,
		     expires_at = excluded.expires_at,
		     placed_by  = excluded.placed_by,
		     lend_to    = excluded.lend_to,
		     updated_at = excluded.updated_at`,
		row.TenantID, row.Scope, row.ScopeID, row.Name, row.Backend, string(row.Definition),
		expires, row.PlacedBy, credentialdef.EncodeLendTo(row.LendTo), now.UnixNano(), now.UnixNano(),
	); err != nil {
		return credentialdef.Row{}, err
	}
	// Re-read so created_at reflects the original insert on an update.
	return s.CredentialDefGet(ctx, row.TenantID, row.Scope, row.ScopeID, row.Name)
}

func (s *Store) CredentialDefGet(ctx context.Context, tenantID, scope, scopeID, name string) (credentialdef.Row, error) {
	var (
		out        credentialdef.Row
		definition string
		lendTo     string
		expires    sql.NullInt64
		createdAt  int64
		updatedAt  int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT tenant_id, scope, scope_id, name, backend, definition, expires_at, placed_by, lend_to, created_at, updated_at
		 FROM credential_defs WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND name = ?`,
		tenantID, scope, scopeID, name,
	).Scan(&out.TenantID, &out.Scope, &out.ScopeID, &out.Name, &out.Backend, &definition, &expires, &out.PlacedBy, &lendTo, &createdAt, &updatedAt)
	if err == sql.ErrNoRows {
		return credentialdef.Row{}, &store.ErrNotFound{Kind: "credential_def", ID: name}
	}
	if err != nil {
		return credentialdef.Row{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.LendTo = credentialdef.DecodeLendTo(lendTo)
	if expires.Valid {
		t := time.Unix(0, expires.Int64)
		out.ExpiresAt = &t
	}
	out.CreatedAt = time.Unix(0, createdAt)
	out.UpdatedAt = time.Unix(0, updatedAt)
	return out, nil
}

func (s *Store) CredentialDefList(ctx context.Context, tenantID, scope, scopeID string) ([]credentialdef.Row, error) {
	return s.credentialDefQuery(ctx,
		`SELECT tenant_id, scope, scope_id, name, backend, definition, expires_at, placed_by, lend_to, created_at, updated_at
		 FROM credential_defs WHERE tenant_id = ? AND scope = ? AND scope_id = ? ORDER BY name`,
		tenantID, scope, scopeID)
}

// CredentialDefAgentScopeHas reports whether the agent scope of any agent of
// tenantID holds a credential named name (credential.Engine.HeldByAnyAgent).
func (s *Store) CredentialDefAgentScopeHas(ctx context.Context, tenantID, name string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM credential_defs WHERE tenant_id = ? AND scope = 'agent' AND name = ? LIMIT 1`,
		tenantID, name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) CredentialDefListAll(ctx context.Context) ([]credentialdef.Row, error) {
	return s.credentialDefQuery(ctx,
		`SELECT tenant_id, scope, scope_id, name, backend, definition, expires_at, placed_by, lend_to, created_at, updated_at
		 FROM credential_defs ORDER BY tenant_id, scope, scope_id, name`)
}

func (s *Store) credentialDefQuery(ctx context.Context, query string, args ...any) ([]credentialdef.Row, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []credentialdef.Row
	for rows.Next() {
		var (
			r          credentialdef.Row
			definition string
			lendTo     string
			expires    sql.NullInt64
			createdAt  int64
			updatedAt  int64
		)
		if err := rows.Scan(&r.TenantID, &r.Scope, &r.ScopeID, &r.Name, &r.Backend, &definition, &expires, &r.PlacedBy, &lendTo, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.LendTo = credentialdef.DecodeLendTo(lendTo)
		if expires.Valid {
			t := time.Unix(0, expires.Int64)
			r.ExpiresAt = &t
		}
		r.CreatedAt = time.Unix(0, createdAt)
		r.UpdatedAt = time.Unix(0, updatedAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) CredentialDefDelete(ctx context.Context, tenantID, scope, scopeID, name string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM credential_defs WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND name = ?`,
		tenantID, scope, scopeID, name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) CredentialDefPutIf(ctx context.Context, row credentialdef.Row, prev json.RawMessage) (credentialdef.Row, bool, error) {
	out, ok, err := s.credentialDefWrote(ctx, row,
		`UPDATE credential_defs SET backend = ?, definition = ?, expires_at = ?, updated_at = ?
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND name = ? AND definition = ?`+credentialDefTimes,
		row.Backend, string(row.Definition), credentialDefExpiry(row), time.Now().UnixNano(),
		row.TenantID, row.Scope, row.ScopeID, row.Name, string(prev))
	if err != nil || ok {
		return out, ok, err
	}
	// Nothing written: a lost race, or no row at all.
	_, err = s.CredentialDefGet(ctx, row.TenantID, row.Scope, row.ScopeID, row.Name)
	return credentialdef.Row{}, false, err
}

func (s *Store) CredentialDefInsert(ctx context.Context, row credentialdef.Row) (credentialdef.Row, bool, error) {
	now := time.Now().UnixNano()
	return s.credentialDefWrote(ctx, row,
		`INSERT INTO credential_defs (tenant_id, scope, scope_id, name, backend, definition, expires_at, placed_by, lend_to, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(tenant_id, scope, scope_id, name) DO NOTHING`+credentialDefTimes,
		row.TenantID, row.Scope, row.ScopeID, row.Name, row.Backend, string(row.Definition),
		credentialDefExpiry(row), row.PlacedBy, credentialdef.EncodeLendTo(row.LendTo), now, now)
}

func (s *Store) CredentialDefReplace(ctx context.Context, row, prev credentialdef.Row) (credentialdef.Row, bool, error) {
	return s.credentialDefWrote(ctx, row,
		`UPDATE credential_defs SET backend = ?, definition = ?, expires_at = ?, placed_by = ?, lend_to = ?, updated_at = ?
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND name = ?
		   AND definition = ? AND placed_by = ? AND lend_to = ?`+credentialDefTimes,
		row.Backend, string(row.Definition), credentialDefExpiry(row), row.PlacedBy, credentialdef.EncodeLendTo(row.LendTo), time.Now().UnixNano(),
		row.TenantID, row.Scope, row.ScopeID, row.Name,
		string(prev.Definition), prev.PlacedBy, credentialdef.EncodeLendTo(prev.LendTo))
}

func (s *Store) CredentialDefDeleteIf(ctx context.Context, prev credentialdef.Row) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM credential_defs
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND name = ? AND definition = ? AND placed_by = ?`,
		prev.TenantID, prev.Scope, prev.ScopeID, prev.Name, string(prev.Definition), prev.PlacedBy)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func credentialDefExpiry(row credentialdef.Row) sql.NullInt64 {
	if row.ExpiresAt == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: row.ExpiresAt.UnixNano(), Valid: true}
}

// credentialDefTimes ends a conditional write with the times it stored.
const credentialDefTimes = ` RETURNING expires_at, created_at, updated_at`

// credentialDefWrote runs one conditional write of row that ends in
// credentialDefTimes. It answers row with the times stored, as a read builds
// them, or false when the write matched no row.
func (s *Store) credentialDefWrote(ctx context.Context, row credentialdef.Row, query string, args ...any) (credentialdef.Row, bool, error) {
	var (
		expires              sql.NullInt64
		createdAt, updatedAt int64
	)
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&expires, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return credentialdef.Row{}, false, nil
	}
	if err != nil {
		return credentialdef.Row{}, false, err
	}
	row.ExpiresAt = nil
	if expires.Valid {
		t := time.Unix(0, expires.Int64)
		row.ExpiresAt = &t
	}
	row.CreatedAt, row.UpdatedAt = time.Unix(0, createdAt), time.Unix(0, updatedAt)
	return row, true, nil
}

func (s *Store) CredentialDefSetLendTo(ctx context.Context, tenantID, scope, scopeID, name string, lendTo []string, placedBy string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE credential_defs SET lend_to = ?, updated_at = ?
		 WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND name = ? AND placed_by = ?`,
		credentialdef.EncodeLendTo(lendTo), time.Now().UnixNano(),
		tenantID, scope, scopeID, name, placedBy)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
