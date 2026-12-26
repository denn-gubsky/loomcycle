package config

import (
	"fmt"
	"strings"
)

// The auth guard's modes (RFC JB §8). `block` and `decoy` are planned.
const (
	// AuthGuardLimits: only the limit on wrong credentials from one address.
	AuthGuardLimits = "limits"
	// AuthGuardObserve also looks for guessing spread over many addresses and
	// raises an alarm. It refuses nothing more. The default.
	AuthGuardObserve = "observe"
)

// AuthGuardConfig is `auth.guard`.
type AuthGuardConfig struct {
	Mode string `yaml:"mode,omitempty"`
}

func resolveGuardMode(v string) (string, error) {
	switch m := strings.ToLower(strings.TrimSpace(v)); m {
	case "":
		return AuthGuardObserve, nil
	case AuthGuardLimits, AuthGuardObserve:
		return m, nil
	case "block", "decoy":
		return "", fmt.Errorf("auth.guard.mode: %q is not available yet; use observe (the default) or limits", m)
	}
	return "", fmt.Errorf("auth.guard.mode: unknown mode %q (want observe or limits)", v)
}

// AuthGuardMode is the guard's mode; observe on a policy nothing resolved.
func (p AuthPolicy) AuthGuardMode() string {
	if p.GuardMode == "" {
		return AuthGuardObserve
	}
	return p.GuardMode
}
