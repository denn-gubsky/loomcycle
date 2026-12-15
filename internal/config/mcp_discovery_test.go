package config

import (
	"strings"
	"testing"
)

// discovery reaches the server's config as written; absent reads as "", the
// tenant's. An unknown value refuses the load: read as the default it would
// send a credential the operator meant to hold back.
func TestLoad_MCPDiscoveryReachesTheServerAndAnUnknownOneIsRefused(t *testing.T) {
	for _, v := range []string{"", MCPDiscoveryTenant, MCPDiscoveryAnonymous} {
		yaml := binaryResultsYAMLHead
		if v != "" {
			yaml += "    discovery: " + v + "\n"
		}
		cfg, err := loadYAMLString(t, yaml)
		if err != nil {
			t.Fatalf("discovery %q: %v", v, err)
		}
		if got := cfg.MCPServers["ms365"].Discovery; got != v {
			t.Errorf("discovery = %q, want %q", got, v)
		}
	}
	_, err := loadYAMLString(t, binaryResultsYAMLHead+"    discovery: nobody\n")
	if err == nil || !strings.Contains(err.Error(), "mcp_servers.ms365") || !strings.Contains(err.Error(), "discovery") {
		t.Errorf("err = %v, want a load error naming the server and the field", err)
	}
}
