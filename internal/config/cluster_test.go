package config

import (
	"strings"
	"testing"
)

func TestCluster_SessionLockIsAdvisoryLeaseOrUnset(t *testing.T) {
	for yaml, want := range map[string]string{
		"":                                    "",
		"cluster: { session_lock: lease }":    "lease",
		"cluster: { session_lock: advisory }": "advisory",
	} {
		cfg, err := loadYAMLString(t, minimalQueueYAML+yaml+"\n")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Cluster.SessionLock != want {
			t.Errorf("%q = %q, want %q", yaml, cfg.Cluster.SessionLock, want)
		}
	}
	for yaml, key := range map[string]string{
		"cluster: { session_lock: leases }": "cluster.session_lock",
		"cluster: { sesion_lock: lease }":   "sesion_lock",
	} {
		if _, err := loadYAMLString(t, minimalQueueYAML+yaml+"\n"); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%q: err = %v, want a refusal naming %s", yaml, err, key)
		}
	}
}
