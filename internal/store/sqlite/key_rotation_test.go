package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/keyrotation/keyrotationtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func TestKeyRotationContract(t *testing.T) {
	keyrotationtest.Run(t, func(t *testing.T) (store.Store, func()) {
		s, err := Open(filepath.Join(t.TempDir(), "rotation.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		return s, func() { _ = s.Close() }
	})
}
