package config

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// AuthGuestsConfig is `auth.guests` (RFC IP): which tenants' users may be
// admitted to another tenant as guests.
type AuthGuestsConfig struct {
	// Sources are the home tenants guests may come from. Empty (the default)
	// turns the feature off.
	Sources []string `yaml:"sources,omitempty"`
	// MaxTTL caps a membership's whole life, counted from its admission. ""
	// or 0: no cap.
	MaxTTL string `yaml:"max_ttl,omitempty"`
}

// AuthGuests is the validated auth.guests.
type AuthGuests struct {
	Sources []string
	MaxTTL  time.Duration
}

// Enabled reports whether any tenant may send guests.
func (g AuthGuests) Enabled() bool { return len(g.Sources) > 0 }

// Allows reports whether homeTenant's users may be guests elsewhere.
func (g AuthGuests) Allows(homeTenant string) bool { return slices.Contains(g.Sources, homeTenant) }

func resolveGuests(c AuthGuestsConfig) (AuthGuests, error) {
	var out AuthGuests
	for _, t := range c.Sources {
		t = strings.TrimSpace(t)
		if !identityTenantRE.MatchString(t) {
			return AuthGuests{}, fmt.Errorf("auth.guests.sources: invalid tenant id %q", t)
		}
		if !slices.Contains(out.Sources, t) {
			out.Sources = append(out.Sources, t)
		}
	}
	if strings.TrimSpace(c.MaxTTL) != "" {
		d, err := parseLifecycleAge("auth.guests.max_ttl", c.MaxTTL, false)
		if err != nil {
			return AuthGuests{}, err
		}
		out.MaxTTL = d
	}
	return out, nil
}
