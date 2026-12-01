package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A workspace's own channels are stored under "_ws/" and named by its agent
// as "@<workspace>/<name>" (RFC HL §2). A yaml channel with either spelling
// would be a declaration, from outside the workspace, of a name inside it.
func TestValidation_RefusesReservedWorkspaceChannelNames(t *testing.T) {
	load := func(name string) error {
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte(`
defaults: { provider: anthropic, model: x }
channels:
  "`+name+`":
    scope: tenant
`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(p)
		return err
	}
	for _, name := range []string{"_ws/ws_1/progress", "_ws/x", "@sim/progress", "@x"} {
		if err := load(name); err == nil || !strings.Contains(err.Error(), "reserved for a workspace's own channels") {
			t.Errorf("channel %q: want the workspace reservation, got %v", name, err)
		}
	}
	// Outside the prefixes: a bare word, and "@" not at the start.
	for _, name := range []string{"_ws", "ws", "a@b"} {
		if err := load(name); err != nil {
			t.Errorf("channel %q is outside the reserved names and must load: %v", name, err)
		}
	}
}
