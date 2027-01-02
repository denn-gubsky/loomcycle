package config

import "fmt"

// DefaultPgMaxOpenConns is the Postgres pool size when
// storage.pg_max_open_conns is unset. store/postgres opens the pool with its own
// DefaultMaxOpenConns and a test there holds the two equal: it cannot import this
// package, because tests of packages config imports open Postgres stores.
const DefaultPgMaxOpenConns int32 = 32

// clusterPoolWarning says when a cluster replica's Postgres pool cannot cover
// its run limit, "" otherwise. A computing continuation pins one connection for
// its session lock, so a limit at the pool size lets runs take every connection
// and then wait, with no timeout, for the one more they need to write their
// events and finish. The rule is the one docs/MULTI-REPLICA.md gives: the run
// limit × 1.5, the half being the reserve for sweepers, heartbeats and admin
// queries.
//
// A warning, not a refusal: an install that sits below the rule and has never
// reached its run limit must keep booting.
func clusterPoolWarning(c *Config) string {
	// A lease pins no connection.
	if c.Env.ReplicaID == "" || c.Cluster.SessionLock == "lease" {
		return ""
	}
	pool := c.Storage.PgMaxOpenConns
	if pool <= 0 {
		pool = DefaultPgMaxOpenConns
	}
	runs := c.Concurrency.MaxConcurrentRuns
	need := runs + (runs+1)/2
	if int(pool) >= need {
		return ""
	}
	return fmt.Sprintf("cluster mode: concurrency.max_concurrent_runs is %d and storage.pg_max_open_conns (LOOMCYCLE_PG_MAX_OPEN_CONNS) is %d, but the pool should hold at least %d: max_concurrent_runs × 1.5, because each computing continuation pins one connection and the rest is for sweepers, heartbeats and admin queries. Under load the runs can hold every connection and wait forever for one more: raise the pool, lower the run limit, or set cluster.session_lock to lease on every replica, which pins none",
		runs, pool, need)
}
