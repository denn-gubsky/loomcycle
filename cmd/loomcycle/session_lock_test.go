package main

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// A second address says pg_dsn is a pooler, through which an advisory session
// lock would be nobody's: unset counts as advisory, whatever the peers do.
func TestDirectDSNNeedsLeases(t *testing.T) {
	for _, tc := range []struct {
		direct, lock string
		refused      bool
	}{
		{"", "", false},
		{"", "advisory", false},
		{"postgres://pooler", "advisory", false}, // the same address
		{"postgres://db", "", true},
		{"postgres://db", "advisory", true},
		{"postgres://db", "lease", false},
	} {
		cfg := &config.Config{}
		cfg.Storage.PgDSN, cfg.Storage.PgDirectDSN = "postgres://pooler", tc.direct
		cfg.Cluster.SessionLock = tc.lock
		if err := directDSNNeedsLeases(cfg); (err != nil) != tc.refused {
			t.Errorf("direct %q, lock %q: %v, refused want %v", tc.direct, tc.lock, err, tc.refused)
		}
	}
}
