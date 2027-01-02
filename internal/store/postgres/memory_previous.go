package postgres

// memory_previous.go — the one previous value a Memory key keeps (RFC HW §3.5).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// pgExecer is what a Memory write needs: the pool, or a transaction.
type pgExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// inTx runs fn in one transaction.
func (s *Store) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// movePreviousPG copies the key's live value (not expired, not superseded)
// into memory_prev, replacing what is there. The live row is locked first, so
// two writers of one key set aside in turn. sameAs, when not "", is the value
// a set is about to write: a live value equal to it is not moved, since writing
// what is already stored must not push out the real previous value. ("" is
// never a stored value: every value is JSON.)
func movePreviousPG(ctx context.Context, tx pgx.Tx, tenantID string, scope store.MemoryScope, scopeID, key, sameAs string, isDelete bool) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM memory WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key = $4 FOR UPDATE`,
		tenantID, string(scope), scopeID, key); err != nil {
		return fmt.Errorf("memory keep previous: %w", err)
	}
	now := time.Now().UTC()
	var deletedAt any
	if isDelete {
		deletedAt = now
	}
	args := []any{now, deletedAt, tenantID, string(scope), scopeID, key}
	sameValue := ""
	if sameAs != "" {
		args = append(args, sameAs)
		sameValue = ` AND value <> $7::jsonb`
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO memory_prev (tenant_id, scope, scope_id, key, value, expires_at, created_at, set_at, replaced_at, deleted_at,
		                          origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at)
		 SELECT tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at, $1::timestamptz, $2::timestamptz,
		        origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at
		   FROM memory
		  WHERE tenant_id = $3 AND scope = $4 AND scope_id = $5 AND key = $6
		    AND superseded_at IS NULL AND (expires_at IS NULL OR expires_at > NOW())`+sameValue+`
		 ON CONFLICT (tenant_id, scope, scope_id, key) DO UPDATE SET
		    value = EXCLUDED.value, expires_at = EXCLUDED.expires_at, created_at = EXCLUDED.created_at,
		    set_at = EXCLUDED.set_at, replaced_at = EXCLUDED.replaced_at, deleted_at = EXCLUDED.deleted_at,
		    origin = EXCLUDED.origin, class = EXCLUDED.class, source_session_id = EXCLUDED.source_session_id,
		    source_run_id = EXCLUDED.source_run_id, observed_at = EXCLUDED.observed_at,
		    valid_at = EXCLUDED.valid_at, invalid_at = EXCLUDED.invalid_at`,
		args...)
	if err != nil {
		return fmt.Errorf("memory keep previous: %w", err)
	}
	return nil
}

const memoryPrevColumns = `value::text, expires_at, created_at, set_at, replaced_at, deleted_at,
	origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at`

// scanMemoryPrevious scans memoryPrevColumns into p, after any lead columns.
func scanMemoryPrevious(r pgx.Row, p *store.MemoryPrevious, lead ...any) error {
	var (
		value                          []byte
		expiresAt, deletedAt           *time.Time
		createdAt, setAt, replacedAt   time.Time
		origin, class, srcSess, srcRun *string
		observedAt, validAt, invalidAt *time.Time
	)
	if err := r.Scan(append(lead, &value, &expiresAt, &createdAt, &setAt, &replacedAt, &deletedAt,
		&origin, &class, &srcSess, &srcRun, &observedAt, &validAt, &invalidAt)...); err != nil {
		return err
	}
	at := func(t *time.Time) time.Time {
		if t == nil {
			return time.Time{}
		}
		return *t
	}
	str := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	p.Value = json.RawMessage(value)
	p.ExpiresAt = at(expiresAt)
	p.CreatedAt, p.UpdatedAt, p.ReplacedAt = createdAt, setAt, replacedAt
	p.Deleted = deletedAt != nil
	p.Provenance = store.MemoryProvenance{Origin: str(origin), Class: str(class), SourceSessionID: str(srcSess), SourceRunID: str(srcRun)}
	p.ObservedAt, p.ValidAt, p.InvalidAt = at(observedAt), at(validAt), at(invalidAt)
	return nil
}

type pgQueryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func memoryPreviousRead(ctx context.Context, q pgQueryRower, lock string, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryPrevious, error) {
	p := store.MemoryPrevious{MemoryEntry: store.MemoryEntry{Key: key}}
	err := scanMemoryPrevious(q.QueryRow(ctx,
		`SELECT `+memoryPrevColumns+` FROM memory_prev
		  WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key = $4
		    AND (expires_at IS NULL OR expires_at > NOW())`+lock,
		tenantID, string(scope), scopeID, key), &p)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MemoryPrevious{}, &store.ErrNotFound{Kind: "memory_prev", ID: key}
	}
	if err != nil {
		return store.MemoryPrevious{}, fmt.Errorf("memory previous get: %w", err)
	}
	return p, nil
}

// MemoryPreviousGet reads a key's previous value — see the interface.
func (s *Store) MemoryPreviousGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryPrevious, error) {
	return memoryPreviousRead(ctx, s.pool, "", tenantID, scope, scopeID, key)
}

// MemorySameValue compares as movePreviousPG does — see the interface. The
// database decides, because jsonb equality also covers number forms (1e2 is
// 100) that a comparison of the text here would have to imitate.
func (s *Store) MemorySameValue(ctx context.Context, a, b json.RawMessage) (bool, error) {
	var same bool
	if err := s.pool.QueryRow(ctx, `SELECT $1::text::jsonb = $2::text::jsonb`, string(a), string(b)).Scan(&same); err != nil {
		return false, fmt.Errorf("memory same value: %w", err)
	}
	return same, nil
}

// MemoryRestorePrevious swaps a key's previous value back in — see the interface.
func (s *Store) MemoryRestorePrevious(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryEntry, error) {
	var out store.MemoryEntry
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		prev, err := memoryPreviousRead(ctx, tx, " FOR UPDATE", tenantID, scope, scopeID, key)
		if err != nil {
			return err
		}
		var live bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM memory WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key = $4
		    AND superseded_at IS NULL AND (expires_at IS NULL OR expires_at > NOW()))`,
			tenantID, string(scope), scopeID, key).Scan(&live); err != nil {
			return err
		}
		// The live value becomes the previous one; with no live value there is
		// nothing to keep and the previous row goes.
		if live {
			if err := movePreviousPG(ctx, tx, tenantID, scope, scopeID, key, "", false); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `DELETE FROM memory_prev WHERE tenant_id = $1 AND scope = $2 AND scope_id = $3 AND key = $4`,
			tenantID, string(scope), scopeID, key); err != nil {
			return err
		}
		now := time.Now().UTC()
		pv := prev.Provenance
		if _, err := tx.Exec(ctx,
			`INSERT INTO memory (tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at,
			                     origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at)
			 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
			 ON CONFLICT (tenant_id, scope, scope_id, key) DO UPDATE SET
			    value = EXCLUDED.value, expires_at = EXCLUDED.expires_at, updated_at = EXCLUDED.updated_at,
			    origin = EXCLUDED.origin, class = EXCLUDED.class, source_session_id = EXCLUDED.source_session_id,
			    source_run_id = EXCLUDED.source_run_id, observed_at = EXCLUDED.observed_at,
			    valid_at = EXCLUDED.valid_at, invalid_at = EXCLUDED.invalid_at, superseded_at = NULL`,
			tenantID, string(scope), scopeID, key, string(prev.Value), pgTimeOrNil(prev.ExpiresAt), prev.CreatedAt, now,
			pgStrOrNil(pv.Origin), pgStrOrNil(pv.Class), pgStrOrNil(pv.SourceSessionID), pgStrOrNil(pv.SourceRunID),
			pgTimeOrNil(prev.ObservedAt), pgTimeOrNil(prev.ValidAt), pgTimeOrNil(prev.InvalidAt)); err != nil {
			return fmt.Errorf("memory restore previous: %w", err)
		}
		out = prev.MemoryEntry
		out.UpdatedAt = now
		return nil
	})
	return out, err
}

func pgTimeOrNil(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

func pgStrOrNil(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// MemoryPreviousSweep removes previous values set aside before cutoff, or
// expired — see the interface.
func (s *Store) MemoryPreviousSweep(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	q := `DELETE FROM memory_prev WHERE ctid IN (
	        SELECT ctid FROM memory_prev
	         WHERE replaced_at < $1 OR (expires_at IS NOT NULL AND expires_at <= NOW())`
	args := []any{cutoff.UTC()}
	if limit > 0 {
		q += ` LIMIT $2`
		args = append(args, limit)
	}
	tag, err := s.pool.Exec(ctx, q+`)`, args...)
	if err != nil {
		return 0, fmt.Errorf("memory previous sweep: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// SnapshotReadMemoryPrevious returns every live memory_prev row — see the interface.
func (s *Store) SnapshotReadMemoryPrevious(ctx context.Context, check ...func(store.MemoryPreviousSnapshotEntry) error) ([]store.MemoryPreviousSnapshotEntry, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT tenant_id, scope, scope_id, key, `+memoryPrevColumns+` FROM memory_prev
		  WHERE expires_at IS NULL OR expires_at > NOW()
		  ORDER BY tenant_id, scope, scope_id, key`)
	if err != nil {
		return nil, fmt.Errorf("snapshot read memory previous: %w", err)
	}
	defer rows.Close()
	var out []store.MemoryPreviousSnapshotEntry
	for rows.Next() {
		var e store.MemoryPreviousSnapshotEntry
		var scope string
		if err := scanMemoryPrevious(rows, &e.MemoryPrevious, &e.TenantID, &scope, &e.ScopeID, &e.Key); err != nil {
			return nil, fmt.Errorf("snapshot read memory previous: %w", err)
		}
		e.Scope = store.MemoryScope(scope)
		if err := store.CheckRow(e, check); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SnapshotRestoreMemoryPrevious inserts one memory_prev row keeping its times
// — see the interface.
func (s *Store) SnapshotRestoreMemoryPrevious(ctx context.Context, e store.MemoryPreviousSnapshotEntry) (bool, error) {
	if e.Scope == "" || e.Key == "" || e.ReplacedAt.IsZero() {
		return false, fmt.Errorf("snapshot restore memory previous: scope, key and replaced_at required")
	}
	var deletedAt any
	if e.Deleted {
		deletedAt = e.ReplacedAt.UTC()
	}
	created := e.CreatedAt
	if created.IsZero() {
		created = e.ReplacedAt
	}
	set := e.UpdatedAt
	if set.IsZero() {
		set = created
	}
	pv := e.Provenance
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO memory_prev (tenant_id, scope, scope_id, key, value, expires_at, created_at, set_at, replaced_at, deleted_at,
		                          origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
		 ON CONFLICT (tenant_id, scope, scope_id, key) DO NOTHING`,
		e.TenantID, string(e.Scope), e.ScopeID, e.Key, string(e.Value), pgTimeOrNil(e.ExpiresAt), created.UTC(), set.UTC(),
		e.ReplacedAt.UTC(), deletedAt, pgStrOrNil(pv.Origin), pgStrOrNil(pv.Class), pgStrOrNil(pv.SourceSessionID), pgStrOrNil(pv.SourceRunID),
		pgTimeOrNil(e.ObservedAt), pgTimeOrNil(e.ValidAt), pgTimeOrNil(e.InvalidAt))
	if err != nil {
		return false, fmt.Errorf("snapshot restore memory previous: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
