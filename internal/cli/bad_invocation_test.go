package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A command the operator typed wrong exits 2 and says what to change, before
// it opens a file, a database or a connection. Exit 1 is for a command that
// was right and could not be done; scripts tell the two apart.
func TestCommands_RefuseABadInvocation(t *testing.T) {
	recipe := filepath.Join(t.TempDir(), "x.json")
	if err := os.WriteFile(recipe, []byte(`{"command":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	claude := buildSampleClaudeRepo(t, t.TempDir())
	type command func([]string, io.Writer, io.Writer) int
	for _, tc := range []struct {
		name string
		run  command
		args []string
		says []string
	}{
		{"agents, no verb", RunAgents, nil, []string{"Usage:"}},
		{"agents, unknown verb", RunAgents, []string{"badverb"}, []string{`unknown agents verb "badverb"`}},
		{"import, no source", RunImport, nil, []string{"Usage"}},
		{"import, unknown source", RunImport, []string{"banana"}, []string{"unknown import source"}},
		{"import, no --from", RunImport, []string{"claude-code"}, []string{"--from"}},
		{"import, --emit-recipes with no overlay root", RunImport, []string{"claude-code", "--from=" + claude, "--emit-recipes"}, []string{"LOOMCYCLE_MCP_RECIPES_ROOT"}},
		{"import, --no-yaml without --emit-recipes", RunImport, []string{"claude-code", "--from=" + claude, "--no-yaml"}, []string{"only valid with --emit-recipes"}},
		{"mcp install, unknown transport", RunMCPInstall, []string{"--transport", "wat", "--json", "--config", "/tmp/lc.yaml"}, []string{"unknown transport"}},
		{"mcp-registry, no verb", RunMCPRegistry, nil, []string{"Usage"}},
		{"mcp-registry, unknown verb", RunMCPRegistry, []string{"frobnicate"}, []string{"frobnicate"}},
		{"mcp-registry show, unknown recipe", RunMCPRegistry, []string{"show", "nonexistent-recipe-xyz"}, []string{"nonexistent-recipe-xyz"}},
		{"mcp-registry append-to-config, no --to", RunMCPRegistry, []string{"append-to-config", "tavily"}, []string{"--to"}},
		{"mcp-registry add, no overlay root", RunMCPRegistry, []string{"add", recipe}, []string{"LOOMCYCLE_MCP_RECIPES_ROOT"}},
		// A missing DSN used to reach a nil connection pool.
		{"migrate up, no DSN", RunMigrate, []string{"up"}, []string{"no DSN"}},
		{"migrate, unknown verb", RunMigrate, []string{"sideways"}, []string{`unknown migrate verb "sideways"`}},
		{"migrate, no verb", RunMigrate, nil, []string{"Usage:"}},
		{"migrate down is destructive and wants --yes", RunMigrate, []string{"down", "--dsn", "postgres://nowhere"}, []string{"--yes"}},
		{"migrate sqlite-to-postgres, no flags", RunMigrate, []string{"sqlite-to-postgres"}, []string{"Usage:"}},
		{"migrate sqlite-to-postgres, no such source", RunMigrate, []string{"sqlite-to-postgres", "--src", "/no/such/file.db", "--dst", "postgres://nowhere"}, []string{"src:"}},
		// No path is not wrong by itself: validate looks where the server would.
		{"validate, nothing to discover", RunValidate, nil, []string{"Usage:", "no config found"}},
		{"validate, no such file", RunValidate, []string{"/no/such/file.yaml"}, []string{"config:", "/no/such/file.yaml"}},
		{"pause, unknown flag", RunPause, []string{"--bogus"}, []string{"-bogus"}},
		{"snapshots export, no id", RunSnapshotsExport, []string{"--target", "http://nowhere"}, []string{"snapshot id is required"}},
		{"snapshots delete, no id", RunSnapshotsDelete, []string{"--target", "http://nowhere"}, []string{"snapshot id is required"}},
		{"restore, no file", RunRestore, []string{"--target", "http://nowhere"}, []string{"is required"}},
		{"restore, no such file", RunRestore, []string{"--target", "http://nowhere", "/no/such/file.json"}, []string{"/no/such/file.json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateLayerEnv(t)
			t.Setenv("LOOMCYCLE_PG_DSN", "")
			t.Setenv(envOverlayRoot, "")
			var stdout, stderr bytes.Buffer
			if rc := tc.run(tc.args, &stdout, &stderr); rc != 2 {
				t.Errorf("rc = %d, want 2", rc)
			}
			for _, want := range tc.says {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr does not say %q: %q", want, stderr.String())
				}
			}
		})
	}
}
