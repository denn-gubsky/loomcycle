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

func (s *Store) CodeAuthoringClosed(ctx context.Context) (bool, error) {
	return sqlshared.CodeAuthoringClosed(ctx, s.shared())
}

func (s *Store) CodeAuthoringClose(ctx context.Context) error {
	return sqlshared.CodeAuthoringClose(ctx, s.shared())
}

func (s *Store) SetCodeAuthoringRule(several func(storedPrincipals, activeAdmins int) bool) {
	s.severalPrincipals.Store(&several)
}

func (s *Store) codeAuthoringRule() func(int, int) bool {
	if p := s.severalPrincipals.Load(); p != nil {
		return *p
	}
	return nil
}
