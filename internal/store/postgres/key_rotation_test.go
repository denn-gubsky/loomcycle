package postgres

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/keyrotation/keyrotationtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func TestKeyRotationContract(t *testing.T) {
	dsn := pgDSNFromEnv(t)
	keyrotationtest.Run(t, func(t *testing.T) (store.Store, func()) {
		fx := freshSchema(t, dsn)
		return fx.store, fx.cleanup
	})
}
