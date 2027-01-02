package postgres_test

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/postgres"
)

// config warns about a pool too small for the run limit, so it must know the
// size an unset setting opens.
func TestDefaultMaxOpenConns_IsTheOneConfigWarnsAbout(t *testing.T) {
	if postgres.DefaultMaxOpenConns != config.DefaultPgMaxOpenConns {
		t.Errorf("the pool opens with %d connections, config assumes %d", postgres.DefaultMaxOpenConns, config.DefaultPgMaxOpenConns)
	}
}
