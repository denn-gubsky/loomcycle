package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// TestDoctor_ReportsAShortHandSetToken: a hand-set LOOMCYCLE_AUTH_TOKEN under
// 32 characters is a FAIL where the server would refuse to start with it (a
// listener beyond loopback, not opted in) and a WARN elsewhere, naming the
// variable, never its value. A minted-length token draws neither.
func TestDoctor_ReportsAShortHandSetToken(t *testing.T) {
	const short, long = "sixteen-chars-xx", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		token, listen, allow string
		want                 string
	}{
		{short, "127.0.0.1:0", "", "[WARN]"},
		{short, "0.0.0.0:0", "", "[FAIL]"},
		{short, "0.0.0.0:0", "1", "[WARN]"},
		{long, "0.0.0.0:0", "", ""},
	} {
		home, _ := isolateLayerEnv(t)
		for _, k := range []string{"LOOMCYCLE_PG_DSN", "LOOMCYCLE_LISTEN_ADDR", "LOOMCYCLE_DATA_DIR"} {
			t.Setenv(k, "")
		}
		t.Setenv("LOOMCYCLE_DATA_DIR", filepath.Join(home, "data"))
		t.Setenv("LOOMCYCLE_LISTEN_ADDR", tc.listen)
		t.Setenv("LOOMCYCLE_ALLOW_SHORT_SECRETS", tc.allow)
		t.Setenv("LOOMCYCLE_AUTH_TOKEN", tc.token)
		writeYAML(t, filepath.Join(home, ".config", "loomcycle", "loomcycle.yaml"), "presets: [personal]\n")

		var stdout, stderr bytes.Buffer
		if code := RunDoctor(nil, &stdout, &stderr); (code != 0) != (tc.want == "[FAIL]") {
			t.Fatalf("%+v: doctor exit=%d:\n%s", tc, code, stdout.String())
		}
		out := stdout.String()
		got := ""
		for _, mark := range []string{"[WARN]", "[FAIL]"} {
			if strings.Contains(out, mark+"  Secret length") {
				got = mark
			}
		}
		if got != tc.want {
			t.Errorf("token of %d characters on %s, allow=%q: %q, want %q:\n%s", len(tc.token), tc.listen, tc.allow, got, tc.want, out)
		}
		if strings.Contains(out, tc.token) {
			t.Errorf("doctor printed the token value")
		}
	}
}
