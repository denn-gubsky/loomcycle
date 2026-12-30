package sqlite

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// DefSeenNow implements store.Store.
func (s *Store) DefSeenNow(ctx context.Context, kind store.DefKind, tenantID, name string) (store.DefSeen, error) {
	return sqlshared.DefSeenNow(ctx, sqlshared.SQLiteDB(s.db), kind, tenantID, name)
}

// checkDefSeen refuses with store.ErrDefChanged when a state in seen no longer
// holds. A writeTx is the database's one writer from its start, so what it
// finds here is still so when it commits.
func checkDefSeen(ctx context.Context, tx *writeTx, kind store.DefKind, tenantID, name string, seen []store.DefSeen) error {
	return sqlshared.CheckDefSeen(ctx, sqlshared.SQLiteConn(tx.conn), kind, tenantID, name, seen)
}
