package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// channels.go — v0.11.5 runtime-declared channel CRUD against the
// `channels` table. yaml-declared channels stay in cfg.Channels
// (in-memory); the HTTP admin layer merges both at read time.

// ChannelsList returns every runtime-declared channel ordered by
// name. Empty slice when no runtime channels exist (vs nil on error).
func (s *Store) ChannelsList(ctx context.Context) ([]store.ChannelRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, tenant_id, description, scope, semantic,
		       default_ttl, max_messages, publisher, period, hold, hooks, webhooks, created_at
		FROM channels
		ORDER BY tenant_id, name
	`)
	if err != nil {
		return nil, fmt.Errorf("channels list: %w", err)
	}
	defer rows.Close()
	out := []store.ChannelRow{}
	for rows.Next() {
		var r store.ChannelRow
		var createdNano int64
		var hooks, webhooks sql.NullString
		if err := rows.Scan(
			&r.Name, &r.TenantID, &r.Description, &r.Scope, &r.Semantic,
			&r.DefaultTTL, &r.MaxMessages, &r.Publisher, &r.Period,
			&r.Hold, &hooks, &webhooks, &createdNano,
		); err != nil {
			return nil, fmt.Errorf("channels list scan: %w", err)
		}
		r.Hooks = hooksFrom(hooks)
		r.Webhooks = hooksFrom(webhooks)
		r.CreatedAt = time.Unix(0, createdNano).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// ChannelGet returns one runtime-declared channel by name. Returns
// *store.ErrNotFound{Kind:"channel"} when the name has no runtime row
// (exp7 I5: a point lookup for the hot declared-check, so a real query
// fault surfaces as an error instead of an empty scan masquerading as
// "not declared").
func (s *Store) ChannelGet(ctx context.Context, tenantID, name string) (store.ChannelRow, error) {
	var r store.ChannelRow
	var createdNano int64
	var hooks, webhooks sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT name, tenant_id, description, scope, semantic,
		       default_ttl, max_messages, publisher, period, hold, hooks, webhooks, created_at
		FROM channels
		WHERE tenant_id = ? AND name = ?
	`, tenantID, name).Scan(
		&r.Name, &r.TenantID, &r.Description, &r.Scope, &r.Semantic,
		&r.DefaultTTL, &r.MaxMessages, &r.Publisher, &r.Period,
		&r.Hold, &hooks, &webhooks, &createdNano,
	)
	r.Hooks = hooksFrom(hooks)
	r.Webhooks = hooksFrom(webhooks)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ChannelRow{}, &store.ErrNotFound{Kind: "channel", ID: name}
	}
	if err != nil {
		return store.ChannelRow{}, fmt.Errorf("channel get: %w", err)
	}
	r.CreatedAt = time.Unix(0, createdNano).UTC()
	return r, nil
}

// ChannelsCreate inserts a new runtime channel. Returns
// *store.ErrConflict{Kind:"channel", ID:name} on PK violation
// (the substrate's standard duplicate-row signal).
func (s *Store) ChannelsCreate(ctx context.Context, row store.ChannelRow) error {
	now := time.Now().UTC()
	if row.CreatedAt.IsZero() {
		row.CreatedAt = now
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO channels (
			name, description, scope, semantic,
			default_ttl, max_messages, publisher, period, hold, hooks, webhooks, created_at, tenant_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		row.Name, row.Description, row.Scope, row.Semantic,
		row.DefaultTTL, row.MaxMessages, row.Publisher, row.Period,
		row.Hold, hooksArg(row.Hooks), webhooksArg(row.Webhooks), row.CreatedAt.UnixNano(), row.TenantID,
	)
	if err != nil {
		// modernc.org/sqlite surfaces UNIQUE-constraint failures
		// as messages containing "UNIQUE constraint failed";
		// catch and translate to the canonical conflict sentinel.
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return &store.ErrConflict{Kind: "channel", ID: row.Name}
		}
		return fmt.Errorf("channels create: %w", err)
	}
	return nil
}

// ChannelsUpdate patches mutable fields on a runtime channel. Nil
// pointers in `patch` leave the corresponding field unchanged.
// Returns *store.ErrNotFound{Kind:"channel"} when the name isn't in
// the runtime table.
func (s *Store) ChannelsUpdate(ctx context.Context, tenantID, name string, patch store.ChannelPatch) error {
	// Build the SET clause dynamically — sqlite doesn't have COALESCE
	// + named-params ergonomics for partial updates, so we just
	// stitch the patch.
	sets := []string{}
	args := []any{}
	if patch.Description != nil {
		sets = append(sets, "description = ?")
		args = append(args, *patch.Description)
	}
	if patch.DefaultTTL != nil {
		sets = append(sets, "default_ttl = ?")
		args = append(args, *patch.DefaultTTL)
	}
	if patch.MaxMessages != nil {
		sets = append(sets, "max_messages = ?")
		args = append(args, *patch.MaxMessages)
	}
	if patch.Semantic != nil {
		sets = append(sets, "semantic = ?")
		args = append(args, *patch.Semantic)
	}
	if patch.Hold != nil {
		sets = append(sets, "hold = ?")
		args = append(args, *patch.Hold)
	}
	if patch.Hooks != nil {
		sets = append(sets, "hooks = ?")
		args = append(args, hooksArg(*patch.Hooks))
	}
	if patch.Webhooks != nil {
		sets = append(sets, "webhooks = ?")
		args = append(args, webhooksArg(*patch.Webhooks))
	}
	if len(sets) == 0 {
		// Nothing to update — verify existence and return.
		var one int
		if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM channels WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return &store.ErrNotFound{Kind: "channel", ID: name}
			}
			return fmt.Errorf("channels update existence: %w", err)
		}
		return nil
	}
	args = append(args, tenantID, name)
	// #nosec G202 -- sets holds constant "col = ?" fragments; values are bound
	res, err := s.db.ExecContext(ctx,
		`UPDATE channels SET `+strings.Join(sets, ", ")+` WHERE tenant_id = ? AND name = ?`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("channels update: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("channels update rows-affected: %w", err)
	}
	if n == 0 {
		return &store.ErrNotFound{Kind: "channel", ID: name}
	}
	return nil
}

// ChannelsDelete removes a runtime channel + cascades deletion of
// its persisted messages + cursors (since the channels table has no
// FK on the older message/cursor tables, the cascade runs in
// application code — one transaction). Returns
// *store.ErrNotFound{Kind:"channel"} when the name isn't in the
// runtime table.
func (s *Store) ChannelsDelete(ctx context.Context, tenantID, name string) error {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return fmt.Errorf("channels delete begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Read the def's scope first: the cascade must delete messages/cursors
	// from the keyspaces they actually live in — this tenant's, and for the
	// operator's global channel the tenants' layers of it (see
	// store.ChannelReadTenants).
	var scope string
	if err := tx.QueryRowContext(ctx, `SELECT scope FROM channels WHERE tenant_id = ? AND name = ?`, tenantID, name).Scan(&scope); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &store.ErrNotFound{Kind: "channel", ID: name}
		}
		return fmt.Errorf("channels delete scope lookup: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM channels WHERE tenant_id = ? AND name = ?`, tenantID, name); err != nil {
		return fmt.Errorf("channels delete: %w", err)
	}
	// Cascade scoped by keyspace so deleting one tenant's channel never
	// touches another tenant's same-named channel: this tenant's rows, plus —
	// for the operator's global channel — the global layer of every tenant
	// that has no channel of that name itself. Only those layers belong to
	// the operator's channel; a tenant with its own row (global or not: a
	// wire publish names its scope) keeps its layer, and deleting a tenant's
	// channel never reaches past that tenant.
	where := `tenant_id = ? AND channel = ?`
	args := []any{tenantID, name}
	if tenantID == store.ChannelOperatorTenant && store.MemoryScope(scope) == store.MemoryScopeGlobal {
		where = `channel = ? AND (tenant_id = ? OR (scope = ? AND tenant_id NOT IN (SELECT tenant_id FROM channels WHERE name = ?)))`
		args = []any{name, tenantID, string(store.MemoryScopeGlobal), name}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM channel_messages WHERE `+where, args...); err != nil {
		return fmt.Errorf("channels delete messages cascade: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM channel_cursors WHERE `+where, args...); err != nil {
		return fmt.Errorf("channels delete cursors cascade: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM channel_hook_state WHERE `+where, args...); err != nil {
		return fmt.Errorf("channels delete hook state cascade: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM team_walk_limit_hits WHERE `+where, args...); err != nil {
		return fmt.Errorf("channels delete walk limit counts cascade: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("channels delete commit: %w", err)
	}
	return nil
}

// ChannelPurge deletes every channel_messages row for `name` and
// returns the count. Leaves the channels row + channel_cursors intact
// — see store.Store.ChannelPurge. One DELETE; no transaction needed.
func (s *Store) ChannelPurge(ctx context.Context, tenantID, name string, scope store.MemoryScope) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("channel purge begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// An empty scope purges every scope.
	where := `tenant_id = ? AND channel = ? AND (? = '' OR scope = ?)`
	res, err := tx.ExecContext(ctx, `DELETE FROM channel_messages WHERE `+where, tenantID, name, string(scope), string(scope))
	if err != nil {
		return 0, fmt.Errorf("channel purge: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("channel purge rows-affected: %w", err)
	}
	// A purged message awaiting hooks takes its hook progress with it.
	if _, err := tx.ExecContext(ctx, `DELETE FROM channel_hook_state WHERE `+where, tenantID, name, string(scope), string(scope)); err != nil {
		return 0, fmt.Errorf("channel purge hook state: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM team_walk_limit_hits WHERE `+where, tenantID, name, string(scope), string(scope)); err != nil {
		return 0, fmt.Errorf("channel purge walk limit counts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("channel purge commit: %w", err)
	}
	return int(n), nil
}

// hooksArg is a channel's hooks as stored: NULL for none (nil, empty, JSON
// null or an empty object), so "no hooks" has one spelling.
func hooksArg(h json.RawMessage) any {
	if store.NoChannelHooks(h) {
		return nil
	}
	return string(h)
}

// webhooksArg is a channel's webhooks as stored: NULL for none, so "no
// webhooks" has one spelling.
func webhooksArg(w json.RawMessage) any {
	if store.NoChannelWebhooks(w) {
		return nil
	}
	return string(w)
}

func hooksFrom(v sql.NullString) json.RawMessage {
	if !v.Valid || v.String == "" {
		return nil
	}
	return json.RawMessage(v.String)
}
