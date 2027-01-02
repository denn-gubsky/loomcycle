package resolve

import (
	"testing"
)

// Cascade MUST apply the IDENTICAL filter so the routing view a restricted
// consumer sees matches what actually runs.
func TestCascade_AppliesKeyableFilter(t *testing.T) {
	priority, tiers := fixtureLibrary()
	r := NewResolver(priority, tiers)
	seedAll(t, r, tiers)

	// Unfiltered cascade lists every low-tier provider in priority order.
	full := r.Cascade(AgentRequest{Name: "ats-filter", Tier: "low"})
	if len(full) < 2 {
		t.Fatalf("unfiltered cascade too short: %+v", full)
	}

	// Filtered cascade lists ONLY the keyable providers.
	filtered := r.Cascade(AgentRequest{
		Name:             "ats-filter",
		Tier:             "low",
		KeyableProviders: map[string]bool{"deepseek": true},
	})
	for _, c := range filtered {
		if c.Provider != "deepseek" {
			t.Errorf("filtered cascade contains un-keyable provider %q", c.Provider)
		}
	}
	if len(filtered) == 0 {
		t.Error("filtered cascade should still contain the keyable deepseek candidate")
	}
}
