package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

func (s *Store) RunVerdictPut(ctx context.Context, v store.RunVerdict) error {
	return sqlshared.RunVerdictPut(ctx, s.shared(), v)
}

func (s *Store) RunVerdictsOf(ctx context.Context, runIDs []string) (map[string][]store.RunVerdict, error) {
	return sqlshared.RunVerdictsOf(ctx, s.shared(), runIDs)
}
