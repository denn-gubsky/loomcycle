package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// doctor repeats the server's boot warning for a reverse proxy that
// auth.trusted_proxies does not list, and falls silent once it is listed.
func TestDoctor_WarnsOfAnUnlistedReverseProxy(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want bool
	}{
		{"presets: [personal]\n", true},
		{"presets: [personal]\nauth:\n  trusted_proxies: [\"10.0.0.2/32\"]\n", false},
	} {
		home, _ := isolateLayerEnv(t)
		t.Setenv("LOOMCYCLE_PG_DSN", "")
		t.Setenv("LOOMCYCLE_DATA_DIR", filepath.Join(home, "data"))
		t.Setenv("LOOMCYCLE_LISTEN_ADDR", "127.0.0.1:0")
		t.Setenv("LOOMCYCLE_PUBLIC_URL", "https://lc.example")
		t.Setenv("LOOMCYCLE_AUTH_TOKEN", strings.Repeat("0123456789abcdef", 4))
		writeYAML(t, filepath.Join(home, ".config", "loomcycle", "loomcycle.yaml"), tc.yaml)
		var stdout, stderr bytes.Buffer
		RunDoctor(nil, &stdout, &stderr)
		if got := strings.Contains(stdout.String(), "[WARN]  Reverse proxy"); got != tc.want {
			t.Errorf("%q: warned %v, want %v:\n%s%s", tc.yaml, got, tc.want, stdout.String(), stderr.String())
		}
	}
}
