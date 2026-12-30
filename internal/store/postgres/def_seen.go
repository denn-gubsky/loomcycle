package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// DefSeenNow implements store.Store.
func (s *Store) DefSeenNow(ctx context.Context, kind store.DefKind, tenantID, name string) (store.DefSeen, error) {
	return sqlshared.DefSeenNow(ctx, sqlshared.PostgresDB(s.pool), kind, tenantID, name)
}

// lockDef makes tx the only writer of (kind, tenantID, name) until it ends,
// then refuses with store.ErrDefChanged when a state in seen no longer holds.
// Every write of an agent's, team's or hook's active pointer or retired flag
// takes it, conditional or not: a condition holds only against writers that
// wait. It is the lock *DefCreate allocates a version under.
//
// A conditional write in a tenant also holds the shared tier's name, shared,
// since what it saw may be that version. Own first, then shared, and a write
// in the shared tier takes only its own: no two can wait for each other.
func lockDef(ctx context.Context, tx pgx.Tx, kind store.DefKind, tenantID, name string, seen []store.DefSeen) error {
	key := func(tenant string) string { return string(kind) + "_def:" + tenant + ":" + name }
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key(tenantID)); err != nil {
		return fmt.Errorf("%s_def lock: %w", kind, err)
	}
	conditional := false
	for _, s := range seen {
		conditional = conditional || s != ""
	}
	if !conditional {
		return nil
	}
	if tenantID != "" {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, key("")); err != nil {
			return fmt.Errorf("%s_def lock: %w", kind, err)
		}
	}
	return sqlshared.CheckDefSeen(ctx, sqlshared.PostgresTx(tx), kind, tenantID, name, seen)
}
