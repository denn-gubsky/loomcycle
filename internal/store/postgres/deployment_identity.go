package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// RFC IF Q3a deployment id — the shared-dialect implementation
// (sqlshared/deployment_identity.go).

func (s *Store) DeploymentIDGetOrCreate(ctx context.Context) (string, error) {
	return sqlshared.DeploymentIDGetOrCreate(ctx, s.shared())
}

func (s *Store) DeploymentIDGet(ctx context.Context) (string, error) {
	return sqlshared.DeploymentIDGet(ctx, s.shared())
}

func (s *Store) DeploymentIDSet(ctx context.Context, id string) error {
	return sqlshared.DeploymentIDSet(ctx, s.shared(), id)
}
