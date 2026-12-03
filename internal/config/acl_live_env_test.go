package config

import (
	"strings"
	"testing"
)

// TestLoadLayers_ACLLiveReadsOnlyItsSpelledSettings pins LOOMCYCLE_ACL_LIVE's
// parse. A value it did not know used to count as set and off, so `true` or
// `yes` turned live access checking off under enforce: the opposite of what
// was written. Only 1/true and 0/false are settings; anything else stops the
// load, and the error names the variable and the values it takes.
func TestLoadLayers_ACLLiveReadsOnlyItsSpelledSettings(t *testing.T) {
	cases := []struct {
		value         string
		live, set     bool
		wantErrSubstr string
	}{
		{value: "", live: false, set: false},
		{value: "   ", live: false, set: false},
		{value: "1", live: true, set: true},
		{value: "0", live: false, set: true},
		{value: "true", live: true, set: true},
		{value: "TRUE", live: true, set: true},
		{value: " True ", live: true, set: true},
		{value: "false", live: false, set: true},
		{value: "FALSE", live: false, set: true},
		{value: "yes", wantErrSubstr: "LOOMCYCLE_ACL_LIVE"},
		{value: "on", wantErrSubstr: "LOOMCYCLE_ACL_LIVE"},
		{value: "2", wantErrSubstr: "LOOMCYCLE_ACL_LIVE"},
	}
	for _, c := range cases {
		t.Run(c.value, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_ACL_LIVE", c.value)
			cfg, err := LoadLayers(Layer{Name: "pin", Data: []byte("{}\n")})
			if c.wantErrSubstr != "" {
				if err == nil {
					t.Fatalf("LOOMCYCLE_ACL_LIVE=%q: load succeeded (live=%v set=%v), want a refusal", c.value, cfg.Env.ACLLive, cfg.Env.ACLLiveSet)
				}
				for _, want := range []string{c.wantErrSubstr, "1", "true", "0", "false"} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("LOOMCYCLE_ACL_LIVE=%q: err = %v, want it to name %q", c.value, err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("LOOMCYCLE_ACL_LIVE=%q: err = %v, want nil", c.value, err)
			}
			if cfg.Env.ACLLive != c.live || cfg.Env.ACLLiveSet != c.set {
				t.Fatalf("LOOMCYCLE_ACL_LIVE=%q: live=%v set=%v, want live=%v set=%v",
					c.value, cfg.Env.ACLLive, cfg.Env.ACLLiveSet, c.live, c.set)
			}
		})
	}
}
