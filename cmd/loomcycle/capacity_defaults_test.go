package main

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// config cannot import the packages it bounds, so each default is written
// twice. They must agree.
func TestCapacityDefaults_ConfigAgreesWithThePackages(t *testing.T) {
	for name, pair := range map[string][2]int{
		"concurrency.max_parked_runs":          {config.DefaultMaxParkedRuns, concurrency.DefaultMaxParked},
		"mcp.max_connections_per_server":       {config.DefaultMCPConnectionsPerServer, mcp.DefaultMaxCallerConns},
		"storage.sqlmem_max_scope_pools":       {config.DefaultSqlMemMaxScopePools, sqlmem.DefaultMaxScopePools},
		"storage.sqlmem_max_connections":       {config.DefaultSqlMemMaxConnections, sqlmem.DefaultMaxConnections},
		"storage.sqlmem_connections_per_scope": {config.DefaultSqlMemConnsPerScope, sqlmem.DefaultConnectionsPerScope},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s: config's default is %d, the package's %d", name, pair[0], pair[1])
		}
	}
}
