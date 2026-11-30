package config

import (
	"strings"
	"testing"
)

// LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES is the HTTP tools' response ceiling (RFC
// HO D1): 256 KiB unset, raised by the operator up to a 64 MiB bound.
func TestHTTPMaxResponseBytes_DefaultsAndTakesARaisedCeiling(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        int64
	}{
		{"unset", "", 256 << 10},
		{"raised", "8388608", 8 << 20},
		{"lowered", "65536", 64 << 10},
		{"at the bound", "67108864", 64 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES", tc.value)
			cfg, err := loadYAMLString(t, "providers: {}\n")
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Env.HTTPMaxResponseBytes; got != tc.want {
				t.Errorf("HTTPMaxResponseBytes = %d, want %d", got, tc.want)
			}
		})
	}
}

// A value that does not parse, is not positive, or is above the 64 MiB bound
// refuses the boot rather than being read as some other ceiling.
func TestHTTPMaxResponseBytes_BadOrOverBoundValueRefusesTheBoot(t *testing.T) {
	for _, v := range []string{"8MiB", "0", "-1", "67108865"} {
		t.Setenv("LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES", v)
		_, err := loadYAMLString(t, "providers: {}\n")
		if err == nil || !strings.Contains(err.Error(), "LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES") {
			t.Errorf("%q: err = %v, want it to name LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES", v, err)
		}
	}
}
