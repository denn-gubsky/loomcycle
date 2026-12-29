package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
)

func TestAgentRegistrantContract(t *testing.T) {
	storetest.RunAgentRegistrant(t, func(t *testing.T) (store.Store, func()) {
		s := newTestStore(t)
		return s, func() { _ = s.Close() }
	})
}

func TestAgentRegistrant_AnOldServersReplacementIsUnrecorded(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	storetest.RunAgentRegistrantOldReplace(t, s, func(created time.Time) error {
		_, err := s.db.ExecContext(context.Background(), `
			INSERT INTO dynamic_agents (tenant_id, name, definition, created_at, expires_at, description)
			VALUES ('acme', 'desk', '{}', ?, 0, 'old')
			ON CONFLICT(tenant_id, name) DO UPDATE SET definition = excluded.definition, created_at = excluded.created_at,
				expires_at = excluded.expires_at, description = excluded.description`, created.UnixNano())
		return err
	})
}
