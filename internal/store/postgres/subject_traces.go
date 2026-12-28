package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

func (s *Store) SubjectTraceCount(ctx context.Context, tenantID, subject string) (map[string]int, error) {
	return sqlshared.SubjectTraceCount(ctx, s.shared(), tenantID, subject)
}

func (s *Store) SubjectTraceErase(ctx context.Context, tenantID, subject string) (map[string]int, error) {
	return sqlshared.SubjectTraceErase(ctx, s.shared(), tenantID, subject)
}

func (s *Store) SubjectTraceCountDeployment(ctx context.Context, subject string) (map[string]int, error) {
	return sqlshared.SubjectTraceCountDeployment(ctx, s.shared(), subject)
}
