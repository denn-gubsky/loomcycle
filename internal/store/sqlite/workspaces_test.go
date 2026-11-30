package sqlite

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
)

func TestWorkspaceContract(t *testing.T) {
	storetest.RunWorkspaces(t, func(t *testing.T) (store.Store, func()) {
		s := newTestStore(t)
		return s, func() { _ = s.Close() }
	})
}

func TestWorkspaceChannels_ASetFromNoneWinsOverAStoredNone(t *testing.T) {
	s := newTestStore(t)
	defer func() { _ = s.Close() }()
	storetest.RunWorkspaceChannelsStoredNone(t, s, func(t *testing.T, tenantID, id, value string) {
		t.Helper()
		if _, err := s.db.Exec(`UPDATE workspaces SET channels = ? WHERE tenant_id = ? AND id = ?`, value, tenantID, id); err != nil {
			t.Fatalf("write channels %q: %v", value, err)
		}
	})
}
