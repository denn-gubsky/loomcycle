package sqlite

// memory_previous.go — the one previous value a Memory key keeps (RFC HW §3.5).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// execer is what a Memory write needs: the pool, or a pinned connection inside
// a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// inImmediateTxn runs fn in BEGIN IMMEDIATE on a pinned connection, as
// MemoryIncrement does: the write lock is taken at BEGIN, so the read inside
// the move and the write after it cannot interleave with another writer.
func (s *Store) inImmediateTxn(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// movePrevious copies the key's live value (not expired, not superseded) into
// memory_prev, replacing what is there. sameAs, when not "", is the value a
// set is about to write: a live value equal to it is not moved, since writing
// what is already stored must not push out the real previous value. ("" is
// never a stored value: every value is JSON.)
func movePrevious(ctx context.Context, ex execer, tenantID string, scope store.MemoryScope, scopeID, key, sameAs string, isDelete bool) error {
	now := time.Now().UnixNano()
	var deletedAt any
	if isDelete {
		deletedAt = now
	}
	args := []any{now, deletedAt, tenantID, string(scope), scopeID, key, now}
	sameValue := ""
	if sameAs != "" {
		sameValue = ` AND value <> ?`
		args = append(args, sameAs)
	}
	_, err := ex.ExecContext(ctx,
		`INSERT INTO memory_prev(tenant_id, scope, scope_id, key, value, expires_at, created_at, set_at, replaced_at, deleted_at,
		                         origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at)
		 SELECT tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at, ?, ?,
		        origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at
		   FROM memory
		  WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?
		    AND superseded_at IS NULL AND (expires_at IS NULL OR expires_at > ?)`+sameValue+`
		 ON CONFLICT(tenant_id, scope, scope_id, key) DO UPDATE SET
		    value = excluded.value, expires_at = excluded.expires_at, created_at = excluded.created_at,
		    set_at = excluded.set_at, replaced_at = excluded.replaced_at, deleted_at = excluded.deleted_at,
		    origin = excluded.origin, class = excluded.class, source_session_id = excluded.source_session_id,
		    source_run_id = excluded.source_run_id, observed_at = excluded.observed_at,
		    valid_at = excluded.valid_at, invalid_at = excluded.invalid_at`,
		args...)
	if err != nil {
		return fmt.Errorf("memory keep previous: %w", err)
	}
	return nil
}

const memoryPrevColumns = `value, expires_at, created_at, set_at, replaced_at, deleted_at,
	origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at`

// scanMemoryPrevious scans memoryPrevColumns into p, after any lead columns.
func scanMemoryPrevious(r rowScanner, p *store.MemoryPrevious, lead ...any) error {
	var (
		value                          string
		expiresAt, deletedAt           sql.NullInt64
		createdAt, setAt, replacedAt   int64
		origin, class, srcSess, srcRun sql.NullString
		observedAt, validAt, invalidAt sql.NullInt64
	)
	if err := r.Scan(append(lead, &value, &expiresAt, &createdAt, &setAt, &replacedAt, &deletedAt,
		&origin, &class, &srcSess, &srcRun, &observedAt, &validAt, &invalidAt)...); err != nil {
		return err
	}
	ns := func(v sql.NullInt64) time.Time {
		if !v.Valid {
			return time.Time{}
		}
		return time.Unix(0, v.Int64)
	}
	p.Value = json.RawMessage(value)
	p.ExpiresAt = ns(expiresAt)
	p.CreatedAt = time.Unix(0, createdAt)
	p.UpdatedAt = time.Unix(0, setAt)
	p.ReplacedAt = time.Unix(0, replacedAt)
	p.Deleted = deletedAt.Valid
	p.Provenance = store.MemoryProvenance{Origin: origin.String, Class: class.String, SourceSessionID: srcSess.String, SourceRunID: srcRun.String}
	p.ObservedAt, p.ValidAt, p.InvalidAt = ns(observedAt), ns(validAt), ns(invalidAt)
	return nil
}

// MemoryPreviousGet reads a key's previous value — see the interface.
func (s *Store) MemoryPreviousGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryPrevious, error) {
	return memoryPreviousRead(ctx, s.db, tenantID, scope, scopeID, key)
}

// MemorySameValue compares text, as movePrevious does — see the interface.
func (s *Store) MemorySameValue(_ context.Context, a, b json.RawMessage) (bool, error) {
	return string(a) == string(b), nil
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func memoryPreviousRead(ctx context.Context, q queryRower, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryPrevious, error) {
	p := store.MemoryPrevious{MemoryEntry: store.MemoryEntry{Key: key}}
	err := scanMemoryPrevious(q.QueryRowContext(ctx,
		`SELECT `+memoryPrevColumns+` FROM memory_prev
		  WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?
		    AND (expires_at IS NULL OR expires_at > ?)`,
		tenantID, string(scope), scopeID, key, time.Now().UnixNano()), &p)
	if errors.Is(err, sql.ErrNoRows) {
		return store.MemoryPrevious{}, &store.ErrNotFound{Kind: "memory_prev", ID: key}
	}
	if err != nil {
		return store.MemoryPrevious{}, fmt.Errorf("memory previous get: %w", err)
	}
	return p, nil
}

// MemoryRestorePrevious swaps a key's previous value back in — see the interface.
func (s *Store) MemoryRestorePrevious(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryEntry, error) {
	var out store.MemoryEntry
	err := s.inImmediateTxn(ctx, func(conn *sql.Conn) error {
		prev, err := memoryPreviousRead(ctx, conn, tenantID, scope, scopeID, key)
		if err != nil {
			return err
		}
		// The live value becomes the previous one; with no live value there
		// is nothing to keep and the previous row goes.
		var live int
		lerr := conn.QueryRowContext(ctx, `SELECT count(*) FROM memory WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?
		    AND superseded_at IS NULL AND (expires_at IS NULL OR expires_at > ?)`,
			tenantID, string(scope), scopeID, key, time.Now().UnixNano()).Scan(&live)
		if lerr != nil {
			return lerr
		}
		if live > 0 {
			if err := movePrevious(ctx, conn, tenantID, scope, scopeID, key, "", false); err != nil {
				return err
			}
		} else if _, err := conn.ExecContext(ctx, `DELETE FROM memory_prev WHERE tenant_id = ? AND scope = ? AND scope_id = ? AND key = ?`,
			tenantID, string(scope), scopeID, key); err != nil {
			return err
		}
		now := time.Now().UnixNano()
		nsOrNil := func(t time.Time) any {
			if t.IsZero() {
				return nil
			}
			return t.UnixNano()
		}
		strOrNil := func(v string) any {
			if v == "" {
				return nil
			}
			return v
		}
		pv := prev.Provenance
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO memory(tenant_id, scope, scope_id, key, value, expires_at, created_at, updated_at,
			                    origin, class, source_session_id, source_run_id, observed_at, valid_at, invalid_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(tenant_id, scope, scope_id, key) DO UPDATE SET
			    value = excluded.value, expires_at = excluded.expires_at, updated_at = excluded.updated_at,
			    origin = excluded.origin, class = excluded.class, source_session_id = excluded.source_session_id,
			    source_run_id = excluded.source_run_id, observed_at = excluded.observed_at,
			    valid_at = excluded.valid_at, invalid_at = excluded.invalid_at, superseded_at = NULL`,
			tenantID, string(scope), scopeID, key, string(prev.Value), nsOrNil(prev.ExpiresAt), prev.CreatedAt.UnixNano(), now,
			strOrNil(pv.Origin), strOrNil(pv.Class), strOrNil(pv.SourceSessionID), strOrNil(pv.SourceRunID),
			nsOrNil(prev.ObservedAt), nsOrNil(prev.ValidAt), nsOrNil(prev.InvalidAt)); err != nil {
			return fmt.Errorf("memory restore previous: %w", err)
		}
		out = prev.MemoryEntry
		out.UpdatedAt = time.Unix(0, now)
		return nil
	})
	return out, err
}

// MemoryPreviousSweep removes previous values set aside before cutoff, or
// expired — see the interface.
func (s *Store) MemoryPreviousSweep(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	q := `DELETE FROM memory_prev WHERE rowid IN (
	        SELECT rowid FROM memory_prev
	         WHERE replaced_at < ? OR (expires_at IS NOT NULL AND expires_at <= ?)`
	args := []any{cutoff.UnixNano(), time.Now().UnixNano()}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	res, err := s.db.ExecContext(ctx, q+`)`, args...)
	if err != nil {
		return 0, fmt.Errorf("memory previous sweep: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// SnapshotReadMemoryPrevious returns every live memory_prev row — see the interface.
func (s *Store) SnapshotReadMemoryPrevious(ctx context.Context, check ...func(store.MemoryPreviousSnapshotEntry) error) ([]store.MemoryPreviousSnapshotEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT tenant_id, scope, scope_id, key, `+memoryPrevColumns+` FROM memory_prev
		  WHERE expires_at IS NULL OR expires_at > ?
		  ORDER BY tenant_id, scope, scope_id, key`, time.Now().UnixNano())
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
	nsOrNil := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return t.UnixNano()
	}
	strOrNil := func(v string) any {
		if v == "" {
			return nil
		}
		return v
	}
	var deletedAt any
	if e.Deleted {
		deletedAt = e.ReplacedAt.UnixNano()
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
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO memory_prev(tenant_id, scope, scope_id, key, `+memoryPrevColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.TenantID, string(e.Scope), e.ScopeID, e.Key, string(e.Value), nsOrNil(e.ExpiresAt), created.UnixNano(), set.UnixNano(),
		e.ReplacedAt.UnixNano(), deletedAt, strOrNil(pv.Origin), strOrNil(pv.Class), strOrNil(pv.SourceSessionID), strOrNil(pv.SourceRunID),
		nsOrNil(e.ObservedAt), nsOrNil(e.ValidAt), nsOrNil(e.InvalidAt))
	if err != nil {
		return false, fmt.Errorf("snapshot restore memory previous: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}
