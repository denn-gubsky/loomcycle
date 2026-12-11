package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// TestDoctor_WarnsOnAShortHandSetToken pins ruling R10 (A-7): a hand-set
// LOOMCYCLE_AUTH_TOKEN under 32 characters is a WARN naming the variable,
// never its value; doctor still passes. A minted-length token draws none.
func TestDoctor_WarnsOnAShortHandSetToken(t *testing.T) {
	for _, tc := range []struct {
		token    string
		wantWarn bool
	}{
		{"sixteen-chars-xx", true},
		{"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", false},
	} {
		home, _ := isolateLayerEnv(t)
		for _, k := range []string{"LOOMCYCLE_PG_DSN", "LOOMCYCLE_LISTEN_ADDR", "LOOMCYCLE_DATA_DIR"} {
			t.Setenv(k, "")
		}
		t.Setenv("LOOMCYCLE_DATA_DIR", filepath.Join(home, "data"))
		t.Setenv("LOOMCYCLE_LISTEN_ADDR", "127.0.0.1:0")
		t.Setenv("LOOMCYCLE_AUTH_TOKEN", tc.token)
		writeYAML(t, filepath.Join(home, ".config", "loomcycle", "loomcycle.yaml"), "presets: [personal]\n")

		var stdout, stderr bytes.Buffer
		if code := RunDoctor(nil, &stdout, &stderr); code != 0 {
			t.Fatalf("doctor exit=%d:\n%s", code, stdout.String())
		}
		out := stdout.String()
		warned := strings.Contains(out, "[WARN]  Secret length") && strings.Contains(out, "LOOMCYCLE_AUTH_TOKEN")
		if warned != tc.wantWarn {
			t.Errorf("token of %d characters: warned=%v, want %v:\n%s", len(tc.token), warned, tc.wantWarn, out)
		}
		if strings.Contains(out, tc.token) {
			t.Errorf("doctor printed the token value")
		}
	}
}
