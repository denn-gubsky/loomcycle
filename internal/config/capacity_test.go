package config

import (
	"strings"
	"testing"
)

// The bounds that were constants keep their values when unset, take the yaml,
// and refuse a negative by name.
func TestCapacity_DefaultsYAMLAndRefusals(t *testing.T) {
	read := func(c *Config) [4]int {
		return [4]int{c.Concurrency.MaxParkedRuns, c.MCP.MaxConnectionsPerServer, c.Storage.SqlMemMaxScopePools, c.OutboundWebhooks.Resolved().Concurrency}
	}
	for yaml, want := range map[string][4]int{
		"": {512, 64, 32, 16},
		"concurrency: { max_parked_runs: 2000 }\nmcp: { max_connections_per_server: 256 }\nstorage: { sqlmem_max_scope_pools: 100 }\noutbound_webhooks: { concurrency: 40 }\n": {2000, 256, 100, 40},
	} {
		cfg, err := loadYAMLString(t, minimalQueueYAML+yaml)
		if err != nil {
			t.Fatal(err)
		}
		if got := read(cfg); got != want {
			t.Errorf("%q = %v, want %v", yaml, got, want)
		}
	}
	for yaml, key := range map[string]string{
		"concurrency: { max_parked_runs: -1 }":            "concurrency.max_parked_runs",
		"concurrency: { max_queued_walks_per_group: -1 }": "concurrency.max_queued_walks_per_group",
		"mcp: { max_connections_per_server: -1 }":         "mcp.max_connections_per_server",
		"mcp: { max_conections_per_server: 8 }":           "max_conections_per_server",
		"storage: { sqlmem_max_scope_pools: -1 }":         "storage.sqlmem_max_scope_pools",
		"storage: { sqlmem_max_connections: 1 }":          "storage.sqlmem_max_connections",
		"storage: { sqlmem_connections_per_scope: -1 }":   "storage.sqlmem_connections_per_scope",
		"outbound_webhooks: { concurrency: -1 }":          "concurrency",
	} {
		if _, err := loadYAMLString(t, minimalQueueYAML+yaml+"\n"); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%q: err = %v, want a refusal naming %s", yaml, err, key)
		}
	}
}

// Open transactions are held to half the connections on Postgres, so a larger
// number is answered with a warning. The default is no one's choice.
func TestCapacity_MoreOpenTransactionsThanHalfTheConnectionsWarns(t *testing.T) {
	for yaml, want := range map[string]bool{
		"storage: { sqlmem_pg_dsn: postgres://x, sqlmem_max_open_txns: 100 }":                              true,
		"storage: { sqlmem_pg_dsn: postgres://x, sqlmem_max_open_txns: 100, sqlmem_max_connections: 200 }": false,
		"storage: { sqlmem_pg_dsn: postgres://x }":                                                         false,
		"storage: { sqlmem_max_open_txns: 100 }":                                                           false,
	} {
		cfg, err := loadYAMLString(t, minimalQueueYAML+yaml+"\n")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(cfg.Warnings, "\n"), "sqlmem_max_open_txns"); got != want {
			t.Errorf("%s: warned = %v, want %v", yaml, got, want)
		}
	}
}
