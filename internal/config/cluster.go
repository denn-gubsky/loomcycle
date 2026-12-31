package config

import (
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"
)

// ClusterConfig is `cluster`: how the replicas of a cluster work together.
// Without LOOMCYCLE_REPLICA_ID there is no cluster, and it does nothing.
type ClusterConfig struct {
	// SessionLock is how a replica keeps a session's turn to itself across the
	// cluster. "advisory": a Postgres advisory lock, which pins a pool
	// connection for each computing continuation. "lease": a row renewed every
	// 15 seconds, which pins none. Empty follows the live replicas, and is
	// advisory when there are none. All replicas must use the same one: a
	// replica set to another than the live ones refuses to start.
	SessionLock string `yaml:"session_lock,omitempty"`
}

func (c *ClusterConfig) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "cluster", nil, reflect.TypeOf(*c)); err != nil {
		return err
	}
	type plain ClusterConfig
	return n.Decode((*plain)(c))
}

func validateCluster(c *Config) error {
	switch c.Cluster.SessionLock {
	case "", "advisory", "lease":
		return nil
	}
	return fmt.Errorf("cluster.session_lock is %q; want advisory or lease", c.Cluster.SessionLock)
}
