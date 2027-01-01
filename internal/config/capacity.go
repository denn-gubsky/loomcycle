package config

import (
	"errors"
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"
)

// MCPConfig is `mcp`: the operator's bounds on the client side of MCP. The
// servers themselves are `mcp_servers`.
type MCPConfig struct {
	// MaxConnectionsPerServer is how many callers' connections a replica keeps
	// to one server whose headers name a credential, where every caller has its
	// own. Past it the one unused longest is closed, and its caller opens
	// another at its next call. Default 64. Read at start.
	MaxConnectionsPerServer int `yaml:"max_connections_per_server,omitempty"`
}

func (m *MCPConfig) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "mcp", nil, reflect.TypeOf(*m)); err != nil {
		return err
	}
	type plain MCPConfig
	return n.Decode((*plain)(m))
}

// Defaults of the capacity bounds. Each was a constant of the package it
// bounds, which still holds the same value for a caller that sets none.
const (
	DefaultMaxParkedRuns           = 512
	DefaultMCPConnectionsPerServer = 64
	DefaultSqlMemMaxScopePools     = 32
	DefaultSqlMemMaxConnections    = 64
	DefaultSqlMemConnsPerScope     = 2
	DefaultSqlMemMaxOpenTxns       = 64
	DefaultOutboundMaxConcurrency  = 16
)

// applyCapacityDefaults fills the bounds left unset (0).
func applyCapacityDefaults(c *Config) {
	if c.Concurrency.MaxParkedRuns == 0 {
		c.Concurrency.MaxParkedRuns = DefaultMaxParkedRuns
	}
	if c.MCP.MaxConnectionsPerServer == 0 {
		c.MCP.MaxConnectionsPerServer = DefaultMCPConnectionsPerServer
	}
	if c.Storage.SqlMemMaxScopePools == 0 {
		c.Storage.SqlMemMaxScopePools = DefaultSqlMemMaxScopePools
	}
	if c.Storage.SqlMemMaxConnections == 0 {
		c.Storage.SqlMemMaxConnections = DefaultSqlMemMaxConnections
	}
	if c.Storage.SqlMemConnectionsPerScope == 0 {
		c.Storage.SqlMemConnectionsPerScope = DefaultSqlMemConnsPerScope
	}
}

func validateCapacity(c *Config) error {
	if c.Concurrency.MaxParkedRuns < 0 {
		return errors.New("concurrency.max_parked_runs may not be negative")
	}
	if c.MCP.MaxConnectionsPerServer < 0 {
		return errors.New("mcp.max_connections_per_server may not be negative")
	}
	if c.Storage.SqlMemMaxScopePools < 0 {
		return errors.New("storage.sqlmem_max_scope_pools may not be negative")
	}
	// Moving a scope's document tables, and restoring a scope, use two at once.
	if n := c.Storage.SqlMemMaxConnections; n != 0 && n < 2 {
		return errors.New("storage.sqlmem_max_connections must be at least 2")
	}
	if c.Storage.SqlMemConnectionsPerScope < 0 {
		return errors.New("storage.sqlmem_connections_per_scope may not be negative")
	}
	// The default is above half the default bound, so only another value is a
	// choice worth a word.
	if n, most := c.Storage.SqlMemMaxOpenTxns, c.Storage.SqlMemMaxConnections/2; c.Storage.SqlMemPgDSN != "" && most > 0 && n > most && n != DefaultSqlMemMaxOpenTxns {
		c.Warnings = append(c.Warnings, fmt.Sprintf("storage.sqlmem_max_open_txns is %d, but on Postgres open transactions may use at most half of storage.sqlmem_max_connections (%d), so %d apply", n, c.Storage.SqlMemMaxConnections, most))
	}
	return nil
}
