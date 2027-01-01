package config

import (
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/denn-gubsky/loomcycle/internal/agents"
)

// allow_overrides, retention and ephemeral_volumes reach config.AgentDef from
// each place an agent can be declared, and a later layer can set them without
// restating the agent, or say nothing and leave them as they were.
func TestAgentDef_LocksReachItFromEverySource(t *testing.T) {
	check := func(from string, a AgentDef) {
		t.Helper()
		if a.AllowOverrides == nil || *a.AllowOverrides || a.Retention != "none" || a.EphemeralVolumes != "ro" {
			t.Errorf("%s: allow_overrides %v, retention %q, ephemeral_volumes %q; want false, none, ro", from, a.AllowOverrides, a.Retention, a.EphemeralVolumes)
		}
	}
	locked := false
	var fromYAML AgentDef
	if err := yaml.Unmarshal([]byte("{ model: m, allow_overrides: false, retention: none, ephemeral_volumes: ro }"), &fromYAML); err != nil {
		t.Fatal(err)
	}
	check("yaml", fromYAML)
	check("a markdown agent", agentFromDiscovered(&agents.Agent{Name: "a", AllowOverrides: &locked, Retention: "none", EphemeralVolumes: "ro"}))
	merged := mergeAgentDef(AgentDef{Model: "m"}, AgentDef{AllowOverrides: &locked, Retention: "none", EphemeralVolumes: "ro"})
	check("a later layer", merged)
	check("a layer that says nothing", mergeAgentDef(merged, AgentDef{Effort: "low"}))

	var unset AgentDef
	if err := yaml.Unmarshal([]byte("model: m"), &unset); err != nil || unset.AllowOverrides != nil {
		t.Errorf("without the key allow_overrides = %v (err %v), want unset", unset.AllowOverrides, err)
	}
}

func TestValidateEphemeralVolumes(t *testing.T) {
	for value, want := range map[string]string{
		"": "", "ro": "",
		"rw": "unknown value", "RO": "unknown value", "none": "unknown value", "read-only": "unknown value",
	} {
		t.Run(value, func(t *testing.T) { wantRefusal(t, ValidateEphemeralVolumes(value), want) })
	}
}
