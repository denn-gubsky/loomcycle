package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// RFC L OSS multi-tenant authorization — OperatorTokenDef storage.
// Bearer tokens bound to an authoritative principal. NOT versioned or
// forkable: identity is token_hash, lifecycle is rotate→grace→retire.
// retired_at is stored as epoch-nanos (NULL = never retired); validity
// (NULL or now < retired_at) is decided by the auth layer, not here.
// expires_at is stored the same way (NULL = never expires).

const operatorTokenDefSelect = `SELECT def_id, name, tenant_id, subject, token_hash,
	allowed_scopes, created_at, created_by_agent_id, created_by_run_id,
	rotated_from, retired_at, expires_at, restrictions, issued_by_gate, authority, oauth_client, oauth_family FROM operator_token_defs`

func scanOperatorTokenDef(sc interface{ Scan(...any) error }) (store.OperatorTokenDefRow, error) {
	var (
		row        store.OperatorTokenDefRow
		scopesJSON string
		createdNs  int64
		agent      sql.NullString
		runID      sql.NullString
		rotated    sql.NullString
		retiredNs  sql.NullInt64
		expiresNs  sql.NullInt64
		restrict   sql.NullString
	)
	if err := sc.Scan(&row.DefID, &row.Name, &row.TenantID, &row.Subject, &row.TokenHash,
		&scopesJSON, &createdNs, &agent, &runID, &rotated, &retiredNs, &expiresNs, &restrict, &row.IssuedByGate,
		&row.Authority, &row.OAuthClient, &row.OAuthFamily); err != nil {
		return store.OperatorTokenDefRow{}, err
	}
	if err := json.Unmarshal([]byte(scopesJSON), &row.AllowedScopes); err != nil {
		return store.OperatorTokenDefRow{}, fmt.Errorf("operator_token_def: decode allowed_scopes: %w", err)
	}
	row.CreatedAt = time.Unix(0, createdNs)
	row.CreatedByAgentID = agent.String
	row.CreatedByRunID = runID.String
	row.RotatedFrom = rotated.String
	if retiredNs.Valid {
		row.RetiredAt = time.Unix(0, retiredNs.Int64)
	}
	if expiresNs.Valid {
		row.ExpiresAt = time.Unix(0, expiresNs.Int64)
	}
	row.RestrictionsJSON = restrict.String
	return row, nil
}

func (s *Store) OperatorTokenDefCreate(ctx context.Context, row store.OperatorTokenDefRow) (store.OperatorTokenDefRow, error) {
	if row.DefID == "" || row.Name == "" || row.TenantID == "" || row.Subject == "" || row.TokenHash == "" {
		return store.OperatorTokenDefRow{}, fmt.Errorf("operator_token_def: def_id + name + tenant_id + subject + token_hash required")
	}
	if row.AllowedScopes == nil {
		row.AllowedScopes = []string{}
	}
	scopesJSON, err := json.Marshal(row.AllowedScopes)
	if err != nil {
		return store.OperatorTokenDefRow{}, fmt.Errorf("operator_token_def: encode allowed_scopes: %w", err)
	}
	// A token is authority for its subject: close the subject's manager-issued
	// links first (store.PasswordGateStore.AuthRevokeManagerIssued). Not for a
	// single-purpose machine credential, which confers nothing on the
	// subject's account: a person's password link carries no way to it.
	if !auth.HoldsSinglePurposeScope(row.AllowedScopes) {
		if _, err := s.AuthRevokeManagerIssued(ctx, row.TenantID, row.Subject, time.Now().UTC()); err != nil {
			return store.OperatorTokenDefRow{}, fmt.Errorf("operator_token_def: %w", err)
		}
	}
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now()
	}
	var retired, expires any
	if !row.RetiredAt.IsZero() {
		retired = row.RetiredAt.UnixNano()
	}
	if !row.ExpiresAt.IsZero() {
		expires = row.ExpiresAt.UnixNano()
	}
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return store.OperatorTokenDefRow{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO operator_token_defs (
			def_id, name, tenant_id, subject, token_hash, allowed_scopes,
			created_at, created_by_agent_id, created_by_run_id, rotated_from, retired_at, expires_at, restrictions,
			issued_by_gate, authority, oauth_client, oauth_family
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.DefID, row.Name, row.TenantID, row.Subject, row.TokenHash, string(scopesJSON),
		row.CreatedAt.UnixNano(), nilIfEmpty(row.CreatedByAgentID), nilIfEmpty(row.CreatedByRunID),
		nilIfEmpty(row.RotatedFrom), retired, expires, nilIfEmpty(row.RestrictionsJSON), row.IssuedByGate,
		row.Authority, row.OAuthClient, row.OAuthFamily,
	); err != nil {
		return store.OperatorTokenDefRow{}, fmt.Errorf("operator_token_def insert: %w", err)
	}
	// The write transaction is already the only one.
	if err := sqlshared.CloseCodeAuthoringAfterMint(ctx, sqlshared.SQLiteConn(tx.conn), s.codeAuthoringRule(), func() error { return nil }); err != nil {
		return store.OperatorTokenDefRow{}, fmt.Errorf("operator_token_def: %w", err)
	}
	if err := sqlshared.MarkAdminTokenUsed(ctx, sqlshared.SQLiteConn(tx.conn), row.AllowedScopes); err != nil {
		return store.OperatorTokenDefRow{}, fmt.Errorf("operator_token_def: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return store.OperatorTokenDefRow{}, fmt.Errorf("operator_token_def commit: %w", err)
	}
	return row, nil
}

func (s *Store) OperatorTokenDefGet(ctx context.Context, defID string) (store.OperatorTokenDefRow, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.OperatorTokenDefRow{}, err
	}
	defer conn.Close()
	row, err := scanOperatorTokenDef(conn.QueryRowContext(ctx, operatorTokenDefSelect+` WHERE def_id = ?`, defID))
	if err == sql.ErrNoRows {
		return store.OperatorTokenDefRow{}, &store.ErrNotFound{Kind: "operator_token_def", ID: defID}
	}
	return row, err
}

// OperatorTokenDefGetMany reads the rows of defIDs in batches of
// inListBatch, so a listing that needs many tokens costs a few queries,
// not one per row. An id with no row is absent from the map.
func (s *Store) OperatorTokenDefGetMany(ctx context.Context, defIDs []string) (map[string]store.OperatorTokenDefRow, error) {
	out := make(map[string]store.OperatorTokenDefRow, len(defIDs))
	if len(defIDs) == 0 {
		return out, nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	for start := 0; start < len(defIDs); start += inListBatch {
		batch := defIDs[start:min(start+inListBatch, len(defIDs))]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		// #nosec G202 -- the IN list is "?" placeholders; the ids are bound
		rows, err := conn.QueryContext(ctx, operatorTokenDefSelect+` WHERE def_id IN (`+placeholders(len(batch))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r, err := scanOperatorTokenDef(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[r.DefID] = r
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) OperatorTokenDefGetByTokenHash(ctx context.Context, tokenHash string) (store.OperatorTokenDefRow, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.OperatorTokenDefRow{}, err
	}
	defer conn.Close()
	row, err := scanOperatorTokenDef(conn.QueryRowContext(ctx, operatorTokenDefSelect+` WHERE token_hash = ?`, tokenHash))
	if err == sql.ErrNoRows {
		return store.OperatorTokenDefRow{}, &store.ErrNotFound{Kind: "operator_token_def", ID: "<hash>"}
	}
	return row, err
}

func (s *Store) OperatorTokenDefGetCurrentByName(ctx context.Context, name string) (store.OperatorTokenDefRow, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return store.OperatorTokenDefRow{}, err
	}
	defer conn.Close()
	row, err := scanOperatorTokenDef(conn.QueryRowContext(ctx,
		operatorTokenDefSelect+` WHERE name = ? AND retired_at IS NULL
			AND (expires_at IS NULL OR expires_at > ?) ORDER BY created_at DESC LIMIT 1`, name, time.Now().UnixNano()))
	if err == sql.ErrNoRows {
		return store.OperatorTokenDefRow{}, &store.ErrNotFound{Kind: "operator_token_def", ID: name}
	}
	return row, err
}

func (s *Store) OperatorTokenDefListByName(ctx context.Context, name string) ([]store.OperatorTokenDefRow, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, operatorTokenDefSelect+` WHERE name = ? ORDER BY created_at DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.OperatorTokenDefRow
	for rows.Next() {
		r, err := scanOperatorTokenDef(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) OperatorTokenDefListBySubject(ctx context.Context, tenantID, subject string) ([]store.OperatorTokenDefRow, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx,
		operatorTokenDefSelect+` WHERE tenant_id = ? AND subject = ? ORDER BY created_at DESC`, tenantID, subject)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.OperatorTokenDefRow{}
	for rows.Next() {
		r, err := scanOperatorTokenDef(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) OperatorTokenDefListNames(ctx context.Context) ([]store.OperatorTokenDefNameSummary, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	// One summary per (tenant, name): a per-user name repeats across tenants.
	// has_current = any non-retired, non-expired row exists.
	now := time.Now().UnixNano()
	rows, err := conn.QueryContext(ctx, `
		SELECT tenant_id, name,
		       COUNT(*) AS token_count,
		       MAX(created_at) AS last_updated,
		       SUM(CASE WHEN retired_at IS NULL AND (expires_at IS NULL OR expires_at > ?) THEN 1 ELSE 0 END) AS current_count
		FROM operator_token_defs GROUP BY tenant_id, name ORDER BY name, tenant_id`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.OperatorTokenDefNameSummary
	for rows.Next() {
		var (
			sum          store.OperatorTokenDefNameSummary
			lastNs       int64
			currentCount int
		)
		if err := rows.Scan(&sum.TenantID, &sum.Name, &sum.TokenCount, &lastNs, &currentCount); err != nil {
			return nil, err
		}
		sum.LastUpdated = time.Unix(0, lastNs)
		sum.HasCurrent = currentCount > 0
		out = append(out, sum)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Backfill the subject from the newest row of each (tenant, name), and the
	// newest live row's def_id (cheap; the name set is small — operator-managed,
	// not per-request).
	for i := range out {
		r, err := scanOperatorTokenDef(conn.QueryRowContext(ctx,
			operatorTokenDefSelect+` WHERE tenant_id = ? AND name = ? ORDER BY created_at DESC LIMIT 1`,
			out[i].TenantID, out[i].Name))
		if err == nil {
			out[i].Subject = r.Subject
		}
		if !out[i].HasCurrent {
			continue
		}
		var defID string
		err = conn.QueryRowContext(ctx, `SELECT def_id FROM operator_token_defs
			WHERE tenant_id = ? AND name = ? AND retired_at IS NULL AND (expires_at IS NULL OR expires_at > ?)
			ORDER BY created_at DESC LIMIT 1`, out[i].TenantID, out[i].Name, now).Scan(&defID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		out[i].CurrentDefID = defID
	}
	return out, nil
}

// endTokenSQL gives a token its end, or keeps the earlier one it has: a write
// decided on a row read before someone revoked the token must not bring it
// back.
const endTokenSQL = `UPDATE operator_token_defs SET retired_at = MIN(COALESCE(retired_at, ?), ?) WHERE def_id = ?`

func (s *Store) OperatorTokenDefSetRetiredAt(ctx context.Context, defID string, retiredAt time.Time) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	q, args := `UPDATE operator_token_defs SET retired_at = NULL WHERE def_id = ?`, []any{defID}
	if !retiredAt.IsZero() {
		at := retiredAt.UnixNano()
		q, args = endTokenSQL, []any{at, at, defID}
	}
	res, err := conn.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &store.ErrNotFound{Kind: "operator_token_def", ID: defID}
	}
	return nil
}

func (s *Store) OperatorTokenRehash(ctx context.Context, defID, oldHash, newHash string) (bool, error) {
	if defID == "" || oldHash == "" || newHash == "" {
		return false, fmt.Errorf("operator_token_def rehash: def_id + old and new hash required")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	res, err := conn.ExecContext(ctx,
		`UPDATE operator_token_defs SET token_hash = ? WHERE def_id = ? AND token_hash = ?`, newHash, defID, oldHash)
	if err != nil {
		return false, fmt.Errorf("operator_token_def rehash: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func (s *Store) OperatorTokenRehashAll(ctx context.Context, ops []store.OperatorTokenRehashOp) ([]bool, error) {
	if len(ops) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	changed := make([]bool, len(ops))
	for i, op := range ops {
		if op.DefID == "" || op.OldHash == "" || op.NewHash == "" {
			return nil, fmt.Errorf("operator_token_def rehash: def_id + old and new hash required")
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE operator_token_defs SET token_hash = ? WHERE def_id = ? AND token_hash = ?`, op.NewHash, op.DefID, op.OldHash)
		if err != nil {
			return nil, fmt.Errorf("operator_token_def rehash %q: %w", op.DefID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		changed[i] = n == 1
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return changed, nil
}

func (s *Store) OperatorTokenDefCountActiveAdmin(ctx context.Context) (int, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	// Non-retired (retired_at NULL or in the future) tokens whose
	// allowed_scopes JSON array contains "substrate:admin". SQLite has no
	// JSON array containment operator portable across builds, so match the
	// quoted element textually — scopes are a closed catalog with no
	// substrings of each other, so "substrate:admin" can't false-match.
	now := time.Now().UnixNano()
	var n int
	err = conn.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM operator_token_defs
		WHERE (retired_at IS NULL OR retired_at > ?)
		  AND (expires_at IS NULL OR expires_at > ?)
		  AND allowed_scopes LIKE '%"substrate:admin"%'`, now, now).Scan(&n)
	return n, err
}

func (s *Store) OperatorTokenDefAdminEverStored(ctx context.Context) (bool, error) {
	return sqlshared.OperatorTokenDefAdminEverStored(ctx, s.shared())
}

func (s *Store) OperatorTokenDefCountActiveAdminMatching(ctx context.Context, m store.TokenHashMatch) (int, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	now := time.Now().UnixNano()
	q := `SELECT COUNT(*) FROM operator_token_defs
		WHERE (retired_at IS NULL OR retired_at > ?)
		  AND (expires_at IS NULL OR expires_at > ?)
		  AND allowed_scopes LIKE '%"substrate:admin"%'`
	match, margs := tokenHashMatchSQL(m)
	var n int
	err = conn.QueryRowContext(ctx, q+match, append([]any{now, now}, margs...)...).Scan(&n)
	return n, err
}

// tokenHashMatchSQL is m as conditions on token_hash to append to a WHERE
// clause, with their arguments. substr, not LIKE: a prefix is matched
// literally, whatever it contains.
func tokenHashMatchSQL(m store.TokenHashMatch) (string, []any) {
	var (
		q    string
		args []any
	)
	if len(m.Prefixes) > 0 {
		var ors []string
		for _, p := range m.Prefixes {
			ors = append(ors, `substr(token_hash, 1, ?) = ?`)
			args = append(args, len(p), p)
		}
		q += ` AND (` + strings.Join(ors, ` OR `) + `)`
	}
	for _, p := range m.ExcludePrefixes {
		q += ` AND substr(token_hash, 1, ?) <> ?`
		args = append(args, len(p), p)
	}
	return q, args
}

func (s *Store) OperatorTokenDefRetireKeepingAdmin(ctx context.Context, defID string, retiredAt time.Time, m store.TokenHashMatch) (bool, error) {
	if retiredAt.IsZero() {
		return false, fmt.Errorf("operator_token_def retire: retired_at required")
	}
	// BEGIN IMMEDIATE: a second retire waits here and then counts what this
	// one left.
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	match, margs := tokenHashMatchSQL(m)
	var others int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM operator_token_defs
		WHERE def_id <> ? AND retired_at IS NULL AND expires_at IS NULL
		  AND allowed_scopes LIKE '%"substrate:admin"%'`+match,
		append([]any{defID}, margs...)...).Scan(&others); err != nil {
		return false, err
	}
	if others == 0 {
		return false, nil
	}
	at := retiredAt.UnixNano()
	res, err := tx.ExecContext(ctx, endTokenSQL, at, at, defID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, &store.ErrNotFound{Kind: "operator_token_def", ID: defID}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) OperatorTokenDefDeleteExpired(ctx context.Context, before time.Time) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	cutoff := before.UnixNano()
	// A rotated token names its predecessor, and both carry the same expiry,
	// but the predecessor's row may be the only one past the cutoff by a
	// clock tick. Detach the reference first so the delete can never be
	// refused by it.
	if _, err := tx.ExecContext(ctx, `
		UPDATE operator_token_defs SET rotated_from = NULL
		WHERE rotated_from IN (
			SELECT def_id FROM operator_token_defs WHERE expires_at IS NOT NULL AND expires_at < ?)`, cutoff); err != nil {
		return 0, err
	}
	// The token rows are also the registry of tenant spellings a new tenant
	// is checked against for a case-fold collision (tokenTenants), so the
	// last row naming a tenant is kept — expired, it authenticates nothing.
	// A tenant with a row the sweep leaves loses every expired one.
	res, err := tx.ExecContext(ctx, `
		DELETE FROM operator_token_defs
		WHERE expires_at IS NOT NULL AND expires_at < ?
		  AND (EXISTS (SELECT 1 FROM operator_token_defs k
		               WHERE k.tenant_id = operator_token_defs.tenant_id
		                 AND (k.expires_at IS NULL OR k.expires_at >= ?))
		       OR def_id <> (SELECT MAX(k.def_id) FROM operator_token_defs k
		                     WHERE k.tenant_id = operator_token_defs.tenant_id))`, cutoff, cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), tx.Commit()
}
