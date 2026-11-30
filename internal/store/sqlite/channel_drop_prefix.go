package sqlite

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// ChannelDropPrefix deletes a workspace's channels' messages, cursors and
// hook progress in one transaction — see store.Store.ChannelDropPrefix. The
// prefix is compared with substr, never LIKE, so a "_" or "%" in the id is a
// character to match, not a wildcard. substr counts characters on TEXT, so
// the length is the prefix's rune count.
func (s *Store) ChannelDropPrefix(ctx context.Context, tenantID, prefix string) (int, error) {
	if !wsspec.IsWorkspaceChannelPrefix(prefix) {
		return 0, fmt.Errorf("channel drop prefix: %q is not one workspace's channel prefix", prefix)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("channel drop prefix begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	n := utf8.RuneCountInString(prefix)
	res, err := tx.ExecContext(ctx, `DELETE FROM channel_messages WHERE tenant_id = ? AND substr(channel, 1, ?) = ?`, tenantID, n, prefix)
	if err != nil {
		return 0, fmt.Errorf("channel drop prefix messages: %w", err)
	}
	dropped, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("channel drop prefix rows-affected: %w", err)
	}
	for _, q := range []string{
		`DELETE FROM channel_cursors WHERE tenant_id = ? AND substr(channel, 1, ?) = ?`,
		`DELETE FROM channel_hook_state WHERE tenant_id = ? AND substr(channel, 1, ?) = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, tenantID, n, prefix); err != nil {
			return 0, fmt.Errorf("channel drop prefix: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("channel drop prefix commit: %w", err)
	}
	return int(dropped), nil
}
