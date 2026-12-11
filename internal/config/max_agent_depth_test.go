package config

import (
	"strings"
	"testing"
)

// Unset, the sub-agent depth limit is the default; a value inside the bounds
// is taken as written.
func TestMaxAgentDepth_DefaultAndOverride(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"", MaxAgentDepthDefault},
		{"  ", MaxAgentDepthDefault},
		{"1", 1},
		{" 8 ", 8},
		{"16", 16},
	} {
		t.Setenv("LOOMCYCLE_MAX_AGENT_DEPTH", tc.value)
		cfg, err := loadYAMLString(t, "providers: {}\n")
		if err != nil {
			t.Fatalf("%q: %v", tc.value, err)
		}
		if cfg.Env.MaxAgentDepth != tc.want {
			t.Errorf("%q: MaxAgentDepth = %d, want %d", tc.value, cfg.Env.MaxAgentDepth, tc.want)
		}
	}
}

// A value that is not a whole number from 1 to 16 refuses the boot: read as
// the default, a limit the operator meant to lower would stay higher.
func TestMaxAgentDepth_OutOfRangeRefusesTheBoot(t *testing.T) {
	for _, v := range []string{"0", "-1", "17", "100", "abc", "3.5"} {
		t.Setenv("LOOMCYCLE_MAX_AGENT_DEPTH", v)
		_, err := loadYAMLString(t, "providers: {}\n")
		if err == nil || !strings.Contains(err.Error(), "LOOMCYCLE_MAX_AGENT_DEPTH") {
			t.Errorf("%q: err = %v, want a refusal naming LOOMCYCLE_MAX_AGENT_DEPTH", v, err)
		}
	}
}
