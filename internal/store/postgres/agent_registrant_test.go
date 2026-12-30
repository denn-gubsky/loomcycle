package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
)

func TestAgentRegistrantContract(t *testing.T) {
	pool := newSchemaPool(t, pgDSNFromEnv(t))
	storetest.RunAgentRegistrant(t, func(t *testing.T) (store.Store, func()) {
		return pool.fixture(t, false)
	})
}

func TestAgentRegistrant_AnOldServersReplacementIsUnrecorded(t *testing.T) {
	st, cleanup := newSchemaPool(t, pgDSNFromEnv(t)).fixture(t, false)
	defer cleanup()
	storetest.RunAgentRegistrantOldReplace(t, st, func(created time.Time) error {
		_, err := st.(*Store).pool.Exec(context.Background(), `
			INSERT INTO dynamic_agents (tenant_id, name, definition, created_at, expires_at, description)
			VALUES ('acme', 'desk', '{}'::jsonb, $1, 'epoch', 'old')
			ON CONFLICT (tenant_id, name) DO UPDATE SET definition = EXCLUDED.definition, created_at = EXCLUDED.created_at,
				expires_at = EXCLUDED.expires_at, description = EXCLUDED.description`, created)
		return err
	})
}
