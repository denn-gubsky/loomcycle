package config

import (
	"strings"
	"testing"
)

// The default names the binary, its version and the project, and nothing of
// the operator's.
func TestDefaultToolUserAgent_NamesBinaryVersionAndProject(t *testing.T) {
	if got, want := DefaultToolUserAgent("v1.2.3"), "loomcycle/v1.2.3 (+https://github.com/denn-gubsky/loomcycle)"; got != want {
		t.Errorf("DefaultToolUserAgent(v1.2.3) = %q, want %q", got, want)
	}
	if got, want := DefaultToolUserAgent(""), "loomcycle (+https://github.com/denn-gubsky/loomcycle)"; got != want {
		t.Errorf("DefaultToolUserAgent(\"\") = %q, want %q", got, want)
	}
}

// LOOMCYCLE_HTTP_USER_AGENT, when set, replaces the default whole.
func TestHTTPUserAgent_OverrideReplacesTheDefault(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"unset", "", "loomcycle/v1.2.3 (+https://github.com/denn-gubsky/loomcycle)"},
		{"blank", "   ", "loomcycle/v1.2.3 (+https://github.com/denn-gubsky/loomcycle)"},
		{"set", " my-fetcher/1.0 ", "my-fetcher/1.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_HTTP_USER_AGENT", tc.value)
			cfg, err := loadYAMLString(t, "providers: {}\n")
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Env.ToolUserAgent("v1.2.3"); got != tc.want {
				t.Errorf("ToolUserAgent = %q, want %q", got, tc.want)
			}
		})
	}
}

// A value with CR, LF or another control character would split the header (or
// be refused by Go on every request): it refuses the boot instead.
func TestHTTPUserAgent_ControlCharacterRefusesTheBoot(t *testing.T) {
	for _, v := range []string{"a\r\nX-Injected: 1", "a\nb", "a\rb", "a\tb", "a\x7fb"} {
		t.Setenv("LOOMCYCLE_HTTP_USER_AGENT", v)
		_, err := loadYAMLString(t, "providers: {}\n")
		if err == nil || !strings.Contains(err.Error(), "LOOMCYCLE_HTTP_USER_AGENT") {
			t.Errorf("%q: err = %v, want it to name LOOMCYCLE_HTTP_USER_AGENT", v, err)
		}
	}
}
