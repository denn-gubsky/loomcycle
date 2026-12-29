package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

func (s *Store) OperatorTokenDefCountPrincipals(ctx context.Context) (int, error) {
	return sqlshared.OperatorTokenDefCountPrincipals(ctx, s.shared())
}

func (s *Store) EachActiveCodeDef(ctx context.Context, fn func(store.ActiveCodeDef) error) error {
	return sqlshared.EachActiveCodeDef(ctx, s.shared(), fn)
}
