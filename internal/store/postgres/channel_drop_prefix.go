package postgres

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// ChannelDropPrefix deletes a workspace's channels' messages, cursors and
// hook progress in one transaction — see store.Store.ChannelDropPrefix. The
// prefix is compared with substr, never LIKE (whose "_" and "%" would be
// wildcards) and never a range (whose order depends on the column's
// collation). substr counts characters, so the length is the rune count.
func (s *Store) ChannelDropPrefix(ctx context.Context, tenantID, prefix string) (int, error) {
	if !wsspec.IsWorkspaceChannelPrefix(prefix) {
		return 0, fmt.Errorf("channel drop prefix: %q is not one workspace's channel prefix", prefix)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("channel drop prefix begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	where := `tenant_id = $1 AND substr(channel, 1, $2) = $3`
	n := utf8.RuneCountInString(prefix)
	tag, err := tx.Exec(ctx, `DELETE FROM channel_messages WHERE `+where, tenantID, n, prefix)
	if err != nil {
		return 0, fmt.Errorf("channel drop prefix messages: %w", err)
	}
	for _, table := range []string{"channel_cursors", "channel_hook_state"} {
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE `+where, tenantID, n, prefix); err != nil {
			return 0, fmt.Errorf("channel drop prefix %s: %w", table, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("channel drop prefix commit: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
