package config

import (
	"strings"
	"testing"
)

// auth.guard.mode is observe unless the yaml says limits; the planned modes
// are refused by name, so nobody believes they are being blocked for.
func TestAuthGuardMode_DefaultsToObserveAndRefusesWhatIsNotBuilt(t *testing.T) {
	for yaml, want := range map[string]string{
		"agents: {}\n":                           AuthGuardObserve,
		"auth:\n  guard: {}\n":                   AuthGuardObserve,
		"auth:\n  guard: { mode: Observe }\n":    AuthGuardObserve,
		"auth:\n  guard: { mode: \"limits\" }\n": AuthGuardLimits,
	} {
		cfg, err := loadYAMLString(t, yaml)
		if err != nil {
			t.Fatalf("%q: %v", yaml, err)
		}
		if got := cfg.ResolvedAuth.AuthGuardMode(); got != want {
			t.Errorf("%q: mode %q, want %q", yaml, got, want)
		}
	}
	for mode, say := range map[string]string{"block": "not available yet", "decoy": "not available yet", "off": "unknown mode"} {
		if _, err := loadYAMLString(t, "auth:\n  guard: { mode: \""+mode+"\" }\n"); err == nil || !strings.Contains(err.Error(), say) || !strings.Contains(err.Error(), "auth.guard.mode") {
			t.Errorf("mode %s: err = %v, want %q", mode, err, say)
		}
	}
	if got := (AuthPolicy{}).AuthGuardMode(); got != AuthGuardObserve {
		t.Errorf("an unresolved policy: %q", got)
	}
}
