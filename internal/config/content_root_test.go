package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A content root defaults to the matching subdirectory of the config dir, only
// when that subdirectory exists, and the variable always wins, including when
// it is set to the empty string.
func TestContentRoot_DefaultsUnderTheConfigDirUnlessTheVariableIsSet(t *testing.T) {
	dir := t.TempDir()
	withSub, fileSub, empty := filepath.Join(dir, "with"), filepath.Join(dir, "file"), filepath.Join(dir, "empty")
	writeTree(t, map[string]string{
		filepath.Join(withSub, "skills", "a.md"): "x",
		filepath.Join(fileSub, "skills"):         "x", // a file is not a root
		filepath.Join(empty, "other"):            "x",
	})
	const name = "LOOMCYCLE_SKILLS_ROOT"
	const explicit = "/srv/skills"
	for _, tc := range []struct {
		desc      string
		configDir string
		value     string
		want      string
	}{
		{"no config dir, variable unset", "", notSet, ""},
		{"config dir without the subdirectory", empty, notSet, ""},
		{"config dir whose skills entry is a file", fileSub, notSet, ""},
		{"config dir with the subdirectory", withSub, notSet, filepath.Join(withSub, "skills")},
		{"variable set wins over the subdirectory", withSub, explicit, explicit},
		{"variable set to empty declines the default", withSub, "", ""},
		{"variable set with no config dir", "", explicit, explicit},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_CONFIG_DIR", tc.configDir)
			setOrUnset(t, name, tc.value)
			got, defaulted := contentRoot(name, "skills")
			if got != tc.want {
				t.Errorf("contentRoot = %q, want %q", got, tc.want)
			}
			if want := tc.value == notSet && tc.want != ""; defaulted != want {
				t.Errorf("defaulted = %v, want %v", defaulted, want)
			}
		})
	}
}

// writeTree writes each path's file, making its directories.
func writeTree(t *testing.T, files map[string]string) {
	t.Helper()
	for p, body := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The three roots default to their own subdirectories. In an agents directory
// that was only defaulted, a .md file with no frontmatter (a README, a prompt
// body) is not an agent: it is left out and the boot is told. The same
// directory named by its variable loads every file, as it always has. Each
// adopted default is reported once.
func TestLoad_ContentRootsDefaultToTheConfigDirSubdirectories(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, "agents")
	writeTree(t, map[string]string{
		filepath.Join(agentsDir, "helper.md"):   "---\ntools: []\n---\nYou help.\n",
		filepath.Join(agentsDir, "README.md"):   "# Agents\n\nNotes.\n",
		filepath.Join(dir, "help", "topic.md"):  "x",
		filepath.Join(dir, "skills", "note.md"): "x",
	})
	t.Setenv("LOOMCYCLE_CONFIG_DIR", dir)
	for _, name := range []string{"LOOMCYCLE_SKILLS_ROOT", "LOOMCYCLE_AGENTS_ROOT", "LOOMCYCLE_HELP_ROOT"} {
		setOrUnset(t, name, notSet)
	}
	notices := func(cfg *Config, want string) int {
		return strings.Count(strings.Join(cfg.Notices, "\n"), want)
	}

	cfg := mustLoadYAML(t, yamlDefaults)
	if e := cfg.Env; e.SkillsRoot != filepath.Join(dir, "skills") || e.AgentsRoot != agentsDir || e.HelpRoot != filepath.Join(dir, "help") {
		t.Errorf("roots = %q, %q, %q; want the three subdirectories of %s", e.SkillsRoot, e.AgentsRoot, e.HelpRoot, dir)
	}
	if _, ok := cfg.Agents["helper"]; !ok || len(cfg.Agents) != 1 {
		t.Errorf("%d agents (helper: %v), want helper and not README", len(cfg.Agents), ok)
	}
	if n := notices(cfg, filepath.Join(agentsDir, "README.md")); n != 1 {
		t.Errorf("the skipped file is reported %d times, want once: %q", n, cfg.Notices)
	}
	if n := notices(cfg, "LOOMCYCLE_AGENTS_ROOT is not set: using "+agentsDir+","); n != 1 {
		t.Errorf("the adopted default is reported %d times, want once: %q", n, cfg.Notices)
	}

	// Named by their variables, and the last one turned off, nothing is
	// defaulted and there is nothing to tell.
	t.Setenv("LOOMCYCLE_AGENTS_ROOT", agentsDir)
	t.Setenv("LOOMCYCLE_SKILLS_ROOT", filepath.Join(dir, "skills"))
	t.Setenv("LOOMCYCLE_HELP_ROOT", "")
	cfg = mustLoadYAML(t, yamlDefaults)
	if _, ok := cfg.Agents["README"]; !ok {
		t.Error("README.md was skipped in a directory the operator named")
	}
	if len(cfg.Notices) != 0 {
		t.Errorf("notices for explicit roots: %q", cfg.Notices)
	}
}
