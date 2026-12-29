package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// CredentialDef* implements the RFC AR secure credential store on Postgres.
// Flat (tenant_id, scope, scope_id, name) table; `definition` holds only sealed
// ciphertext (inline backend) or an external-backend pointer — never a
// plaintext secret. See internal/store/store.go for the contract.

func (s *Store) CredentialDefPut(ctx context.Context, row credentialdef.Row) (credentialdef.Row, error) {
	now := time.Now().UTC()
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO credential_defs (tenant_id, scope, scope_id, name, backend, definition, expires_at, placed_by, lend_to, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9, $10, $11)
		 ON CONFLICT (tenant_id, scope, scope_id, name) DO UPDATE SET
		     backend    = EXCLUDED.backend,
		     definition = EXCLUDED.definition,
		     expires_at = EXCLUDED.expires_at,
		     placed_by  = EXCLUDED.placed_by,
		     lend_to    = EXCLUDED.lend_to,
		     updated_at = EXCLUDED.updated_at`,
		row.TenantID, row.Scope, row.ScopeID, row.Name, row.Backend, string(row.Definition),
		row.ExpiresAt, row.PlacedBy, credentialdef.EncodeLendTo(row.LendTo), now, now,
	); err != nil {
		return credentialdef.Row{}, err
	}
	return s.CredentialDefGet(ctx, row.TenantID, row.Scope, row.ScopeID, row.Name)
}

func (s *Store) CredentialDefGet(ctx context.Context, tenantID, scope, scopeID, name string) (credentialdef.Row, error) {
	var (
		out        credentialdef.Row
		definition string
		lendTo     string
	)
	err := s.pool.QueryRow(ctx,
		`SELECT tenant_id, scope, scope_id, name, backend, definition::text, expires_at, placed_by, lend_to, created_at, updated_at
		 FROM credential_defs WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND name = $4`,
		tenantID, scope, scopeID, name,
	).Scan(&out.TenantID, &out.Scope, &out.ScopeID, &out.Name, &out.Backend, &definition, &out.ExpiresAt, &out.PlacedBy, &lendTo, &out.CreatedAt, &out.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return credentialdef.Row{}, &store.ErrNotFound{Kind: "credential_def", ID: name}
	}
	if err != nil {
		return credentialdef.Row{}, err
	}
	out.Definition = json.RawMessage(definition)
	out.LendTo = credentialdef.DecodeLendTo(lendTo)
	return out, nil
}

func (s *Store) CredentialDefList(ctx context.Context, tenantID, scope, scopeID string) ([]credentialdef.Row, error) {
	return s.credentialDefQuery(ctx,
		`SELECT tenant_id, scope, scope_id, name, backend, definition::text, expires_at, placed_by, lend_to, created_at, updated_at
		 FROM credential_defs WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 ORDER BY name`,
		tenantID, scope, scopeID)
}

// CredentialDefAgentScopeHas reports whether the agent scope of any agent of
// tenantID holds a credential named name (credential.Engine.HeldByAnyAgent).
func (s *Store) CredentialDefAgentScopeHas(ctx context.Context, tenantID, name string) (bool, error) {
	var one int
	err := s.pool.QueryRow(ctx,
		`SELECT 1 FROM credential_defs WHERE tenant_id = $1 AND scope = 'agent' AND name = $2 LIMIT 1`,
		tenantID, name).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) CredentialDefListAll(ctx context.Context) ([]credentialdef.Row, error) {
	return s.credentialDefQuery(ctx,
		`SELECT tenant_id, scope, scope_id, name, backend, definition::text, expires_at, placed_by, lend_to, created_at, updated_at
		 FROM credential_defs ORDER BY tenant_id, scope, scope_id, name`)
}

func (s *Store) credentialDefQuery(ctx context.Context, query string, args ...any) ([]credentialdef.Row, error) {
	rows, err := s.pool.Query(ctx, query, args...)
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
		)
		if err := rows.Scan(&r.TenantID, &r.Scope, &r.ScopeID, &r.Name, &r.Backend, &definition, &r.ExpiresAt, &r.PlacedBy, &lendTo, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Definition = json.RawMessage(definition)
		r.LendTo = credentialdef.DecodeLendTo(lendTo)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) CredentialDefDelete(ctx context.Context, tenantID, scope, scopeID, name string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM credential_defs WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND name = $4`,
		tenantID, scope, scopeID, name)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *Store) CredentialDefPutIf(ctx context.Context, row credentialdef.Row, prev json.RawMessage) (credentialdef.Row, bool, error) {
	out, ok, err := s.credentialDefWrote(ctx, row,
		`UPDATE credential_defs SET backend = $1, definition = $2::jsonb, expires_at = $3, updated_at = $4
		 WHERE tenant_id = $5 AND scope = $6 AND scope_id = $7 AND name = $8 AND definition = $9::jsonb`+credentialDefTimes,
		row.Backend, string(row.Definition), row.ExpiresAt, time.Now().UTC(),
		row.TenantID, row.Scope, row.ScopeID, row.Name, string(prev))
	if err != nil || ok {
		return out, ok, err
	}
	// Nothing written: a lost race, or no row at all.
	_, err = s.CredentialDefGet(ctx, row.TenantID, row.Scope, row.ScopeID, row.Name)
	return credentialdef.Row{}, false, err
}

// credentialDefTimes ends a conditional write with the times it stored:
// Postgres keeps microseconds, so what was sent is not what a read gives.
const credentialDefTimes = ` RETURNING expires_at, created_at, updated_at`

// credentialDefWrote runs one conditional write of row that ends in
// credentialDefTimes. It answers row with the times stored, or false when the
// write matched no row.
func (s *Store) credentialDefWrote(ctx context.Context, row credentialdef.Row, query string, args ...any) (credentialdef.Row, bool, error) {
	row.ExpiresAt = nil // never scan into the caller's time
	err := s.pool.QueryRow(ctx, query, args...).Scan(&row.ExpiresAt, &row.CreatedAt, &row.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return credentialdef.Row{}, false, nil
	}
	if err != nil {
		return credentialdef.Row{}, false, err
	}
	return row, true, nil
}

func (s *Store) CredentialDefInsert(ctx context.Context, row credentialdef.Row) (credentialdef.Row, bool, error) {
	now := time.Now().UTC()
	return s.credentialDefWrote(ctx, row,
		`INSERT INTO credential_defs (tenant_id, scope, scope_id, name, backend, definition, expires_at, placed_by, lend_to, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9, $10, $11)
		 ON CONFLICT (tenant_id, scope, scope_id, name) DO NOTHING`+credentialDefTimes,
		row.TenantID, row.Scope, row.ScopeID, row.Name, row.Backend, string(row.Definition),
		row.ExpiresAt, row.PlacedBy, credentialdef.EncodeLendTo(row.LendTo), now, now)
}

func (s *Store) CredentialDefReplace(ctx context.Context, row, prev credentialdef.Row) (credentialdef.Row, bool, error) {
	return s.credentialDefWrote(ctx, row,
		`UPDATE credential_defs SET backend = $1, definition = $2::jsonb, expires_at = $3, placed_by = $4, lend_to = $5, updated_at = $6
		 WHERE tenant_id = $7 AND scope = $8 AND scope_id = $9 AND name = $10
		   AND definition = $11::jsonb AND placed_by = $12 AND lend_to = $13`+credentialDefTimes,
		row.Backend, string(row.Definition), row.ExpiresAt, row.PlacedBy, credentialdef.EncodeLendTo(row.LendTo), time.Now().UTC(),
		row.TenantID, row.Scope, row.ScopeID, row.Name,
		string(prev.Definition), prev.PlacedBy, credentialdef.EncodeLendTo(prev.LendTo))
}

func (s *Store) CredentialDefDeleteIf(ctx context.Context, prev credentialdef.Row) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM credential_defs
		 WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND name = $4 AND definition = $5::jsonb AND placed_by = $6`,
		prev.TenantID, prev.Scope, prev.ScopeID, prev.Name, string(prev.Definition), prev.PlacedBy)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (s *Store) CredentialDefSetLendTo(ctx context.Context, tenantID, scope, scopeID, name string, lendTo []string, placedBy string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE credential_defs SET lend_to = $1, updated_at = $2
		 WHERE tenant_id = $3 AND scope = $4 AND scope_id = $5 AND name = $6 AND placed_by = $7`,
		credentialdef.EncodeLendTo(lendTo), time.Now().UTC(),
		tenantID, scope, scopeID, name, placedBy)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
