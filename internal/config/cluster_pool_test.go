package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// In cluster mode each computing continuation pins a pool connection, so a
// run limit the pool cannot cover is warned about at load: boot logs it and
// `loomcycle doctor` reports it. The load itself still succeeds.
func TestLoad_WarnsWhenTheClusterPoolCannotCoverTheRunLimit(t *testing.T) {
	cases := []struct {
		name    string
		replica string
		runs    int
		lock    string // cluster.session_lock
		pool    string // LOOMCYCLE_PG_MAX_OPEN_CONNS; "" is the default of 32
		want    string // the pool size the rule asks for; "" is no warning
	}{
		{name: "single replica", runs: 64},
		{name: "defaults", replica: "a", runs: 8},
		{name: "exactly one and a half times", replica: "a", runs: 32, pool: "48"},
		{name: "one short", replica: "a", runs: 32, pool: "47", want: "at least 48"},
		{name: "default pool, odd limit", replica: "a", runs: 23, want: "at least 35"},
		{name: "leases pin no connection", replica: "a", runs: 32, lock: "lease"},
		{name: "runs at the pool size", replica: "a", runs: 32, want: "at least 48"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_REPLICA_ID", tc.replica)
			t.Setenv("LOOMCYCLE_PG_MAX_OPEN_CONNS", tc.pool)
			path := filepath.Join(t.TempDir(), "loomcycle.yaml")
			yaml := fmt.Sprintf("concurrency:\n  max_concurrent_runs: %d\ncluster: { session_lock: %q }\n", tc.runs, tc.lock)
			if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			var got []string
			for _, w := range cfg.Warnings {
				if strings.Contains(w, "max_concurrent_runs") && strings.Contains(w, "pg_max_open_conns") {
					got = append(got, w)
				}
			}
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("unexpected pool warning: %v", got)
				}
				return
			}
			if len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Fatalf("pool warnings = %v, want one saying %q", got, tc.want)
			}
		})
	}
}
