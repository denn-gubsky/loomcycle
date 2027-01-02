package sqlshared

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TeamWalkLimitRecord implements store.TeamWalkLimitStore. Each count is one
// upsert, so callers on two replicas both count; they lock the rows in the
// order the messages are read in, which is the same for both.
func TeamWalkLimitRecord(ctx context.Context, db DB, hit store.TeamWalkLimitHit) ([]int, error) {
	counts := make([]int, len(hit.Messages))
	err := db.InTx(ctx, func(tx Querier) error {
		at := tx.Dialect().TimeArg(hit.At)
		for i, m := range hit.Messages {
			if err := tx.QueryRow(ctx, `INSERT INTO team_walk_limit_hits (tenant_id, channel, scope, team, message_id, msg_cursor, hits, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, 1, ?)
				ON CONFLICT (tenant_id, channel, scope, team, message_id) DO UPDATE SET
					hits = team_walk_limit_hits.hits + 1, updated_at = excluded.updated_at
				RETURNING hits`,
				hit.TenantID, hit.Channel, string(hit.Scope), hit.Team, m.ID, store.EncodeChannelCursor(m.VisibleAt, m.ID), at).Scan(&counts[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("record team walk limit: %w", err)
	}
	return counts, nil
}

// TeamWalkLimitAckedTx deletes the counts of the messages an ack of cursor
// takes off the queue. Only the shared subscriber's does: no team reads as
// another one.
func TeamWalkLimitAckedTx(ctx context.Context, tx Querier, key store.ChannelCursorKey, cursor string) error {
	if key.Subscriber != store.ChannelSharedSubscriber || key.ScopeID != "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `DELETE FROM team_walk_limit_hits WHERE tenant_id = ? AND channel = ? AND scope = ? AND msg_cursor <= ?`,
		key.TenantID, key.Channel, string(key.Scope), cursor); err != nil {
		return fmt.Errorf("clear team walk limit: %w", err)
	}
	return nil
}

// TeamWalkLimitPrune deletes the counts whose message is gone (expired,
// trimmed, dropped with its workspace). A global channel's message may be in
// the operator's layer.
func TeamWalkLimitPrune(ctx context.Context, q Querier) error {
	if _, err := q.Exec(ctx, `DELETE FROM team_walk_limit_hits WHERE NOT EXISTS (
		SELECT 1 FROM channel_messages m
		WHERE m.tenant_id IN (team_walk_limit_hits.tenant_id, '') AND m.channel = team_walk_limit_hits.channel
			AND m.scope = team_walk_limit_hits.scope AND m.scope_id = '' AND m.id = team_walk_limit_hits.message_id)`); err != nil {
		return fmt.Errorf("prune team walk limit: %w", err)
	}
	return nil
}
