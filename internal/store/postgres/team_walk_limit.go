package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// TeamWalkLimitRecord implements store.TeamWalkLimitStore.
func (s *Store) TeamWalkLimitRecord(ctx context.Context, hit store.TeamWalkLimitHit) ([]int, error) {
	return sqlshared.TeamWalkLimitRecord(ctx, s.shared(), hit)
}
