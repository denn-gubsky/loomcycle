package config

import (
	"strings"
	"testing"
	"time"
)

// LOOMCYCLE_FILE_SESSION_INBOX_TTL is how long a chat's inbox outlives its
// last run (RFC HE F2): 7 days by default, a Go duration with an optional day
// count otherwise.
func TestFileSessionInboxTTL_DefaultsToSevenDaysAndTakesDays(t *testing.T) {
	for _, tc := range []struct {
		name, v string
		want    time.Duration
	}{
		{"unset", "", 7 * 24 * time.Hour},
		{"days", "30d", 30 * 24 * time.Hour},
		{"hours", "12h", 12 * time.Hour},
		{"days and hours", "1d12h", 36 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_FILE_SESSION_INBOX_TTL", tc.v)
			cfg, err := loadYAMLString(t, "providers: {}\n")
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Env.FileSessionInboxTTL; got != tc.want {
				t.Errorf("FileSessionInboxTTL = %v, want %v", got, tc.want)
			}
		})
	}
}

// A value that does not parse, or zero, refuses the boot: read as the default
// or as "keep nothing", either would surprise the operator.
func TestFileSessionInboxTTL_BadOrZeroValueRefusesTheBoot(t *testing.T) {
	for _, v := range []string{"7", "a week", "0", "0s", "-1h"} {
		t.Setenv("LOOMCYCLE_FILE_SESSION_INBOX_TTL", v)
		_, err := loadYAMLString(t, "providers: {}\n")
		if err == nil || !strings.Contains(err.Error(), "LOOMCYCLE_FILE_SESSION_INBOX_TTL") {
			t.Errorf("%q: err = %v, want it to name LOOMCYCLE_FILE_SESSION_INBOX_TTL", v, err)
		}
	}
}
