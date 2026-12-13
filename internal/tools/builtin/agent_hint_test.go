package builtin

import (
	"strings"
	"testing"
)

// TestAgentTool_UsageHintSaysTheChildRunsWithItsOwnGrants (finding B-2): a
// spawned child runs with its own definition's tools, memory, skills and
// definition rights, which may be wider than the parent's (RunPolicy.Inherit).
// The hint must not tell the model, or an operator reading Context op=guide,
// that a sub-agent cannot widen what the caller holds; it names what the child
// does take from the caller as a narrowing.
func TestAgentTool_UsageHintSaysTheChildRunsWithItsOwnGrants(t *testing.T) {
	hint := (&AgentTool{}).UsageHint()
	for _, claim := range []string{"never widen", "cannot widen", "can't widen"} {
		if strings.Contains(strings.ToLower(hint), claim) {
			t.Errorf("hint %q claims a sub-agent %s the caller's grants", hint, claim)
		}
	}
	for _, want := range []string{"its own definition", "host list", "volumes"} {
		if !strings.Contains(hint, want) {
			t.Errorf("hint %q does not say %q", hint, want)
		}
	}
}
