package postgres

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// ChannelDropWorkspaceChannel deletes one workspace channel's messages,
// cursors and hook progress in one transaction — see
// store.Store.ChannelDropWorkspaceChannel.
func (s *Store) ChannelDropWorkspaceChannel(ctx context.Context, tenantID, name string) (int, error) {
	if _, _, ok := wsspec.Split(name); !ok {
		return 0, fmt.Errorf("channel drop: %q is not a workspace channel", name)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("channel drop begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `DELETE FROM channel_messages WHERE tenant_id = $1 AND channel = $2`, tenantID, name)
	if err != nil {
		return 0, fmt.Errorf("channel drop messages: %w", err)
	}
	for _, q := range []string{
		`DELETE FROM channel_cursors WHERE tenant_id = $1 AND channel = $2`,
		`DELETE FROM channel_hook_state WHERE tenant_id = $1 AND channel = $2`,
	} {
		if _, err := tx.Exec(ctx, q, tenantID, name); err != nil {
			return 0, fmt.Errorf("channel drop: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("channel drop commit: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ChannelOrphanWorkspacePrefixes — see store.Store. The id is the text
// between "_ws/" and the next "/", cut with substr and strpos (characters,
// never a pattern); a name with no id is not a workspace's and is skipped.
func (s *Store) ChannelOrphanWorkspacePrefixes(ctx context.Context, limit int) ([]store.ChannelPrefixRef, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT c.tenant_id, substr(c.channel, 1, 4 + strpos(substr(c.channel, 5), '/'))
		 FROM (SELECT tenant_id, channel FROM channel_messages WHERE substr(channel, 1, 4) = '_ws/'
		       UNION
		       SELECT tenant_id, channel FROM channel_cursors WHERE substr(channel, 1, 4) = '_ws/') c
		 WHERE strpos(substr(c.channel, 5), '/') > 1
		   AND NOT EXISTS (SELECT 1 FROM workspaces w
		                   WHERE w.tenant_id = c.tenant_id AND w.id = substr(c.channel, 5, strpos(substr(c.channel, 5), '/') - 1))
		 ORDER BY 1, 2
		 LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("channel orphan workspace prefixes: %w", err)
	}
	defer rows.Close()
	var out []store.ChannelPrefixRef
	for rows.Next() {
		var r store.ChannelPrefixRef
		if err := rows.Scan(&r.TenantID, &r.Prefix); err != nil {
			return nil, fmt.Errorf("channel orphan workspace prefixes scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
