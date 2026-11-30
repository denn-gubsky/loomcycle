package postgres

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
)

func TestWorkspaceContract(t *testing.T) {
	pool := newSchemaPool(t, pgDSNFromEnv(t))
	storetest.RunWorkspaces(t, func(t *testing.T) (store.Store, func()) {
		return pool.fixture(t, false)
	})
}

func TestWorkspaceChannels_ASetFromNoneWinsOverAStoredNone(t *testing.T) {
	pool := newSchemaPool(t, pgDSNFromEnv(t))
	s, cleanup := pool.fixture(t, false)
	defer cleanup()
	pg := s.(*Store)
	storetest.RunWorkspaceChannelsStoredNone(t, s, func(t *testing.T, tenantID, id, value string) {
		t.Helper()
		if _, err := pg.pool.Exec(context.Background(), `UPDATE workspaces SET channels = $1 WHERE tenant_id = $2 AND id = $3`,
			value, tenantID, id); err != nil {
			t.Fatalf("write channels %q: %v", value, err)
		}
	})
}
