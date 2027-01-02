package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// writeAgentMD writes dir/name.md.
func writeAgentMD(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// An agent file is the base and the yaml's entry of the same name overrides it
// field by field. A field one of the two copies missed would be lost without a
// word: a code body fell back to a file that does not exist, and a spawn cap to
// the runtime's default.
func TestDiscoverAgents_TheYAMLOverridesFieldByField(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOOMCYCLE_AGENTS_ROOT", dir)
	const pinned = "provider: anthropic\nmodel: claude-sonnet-4-6\n"
	writeAgentMD(t, dir, "merged", "---\nname: merged\ntools: Read, mcp__jobs__getAgentContext\ntier: low\nmax_tokens: 4096\n---\nprompt body\n")
	writeAgentMD(t, dir, "alone", "---\nname: alone\n"+pinned+"tools: [Read, Edit]\nskills: [helper]\nmax_concurrent_children: 8\n---\nalone body\n")
	writeAgentMD(t, dir, "children", "---\nname: children\nmax_concurrent_children: 8\n---\n")
	writeAgentMD(t, dir, "code", "---\nname: code\nprovider: code-js\ncode: from-md\n---\n")
	writeAgentMD(t, dir, "code-overridden", "---\nname: code-overridden\nprovider: code-js\ncode: from-md\n---\n")
	writeAgentMD(t, dir, "no-tools", "---\nname: no-tools\n"+pinned+"tools: [Read, Edit]\n---\nbody\n")

	agents := mustLoadYAML(t, yamlDefaults+`agents:
  merged: { max_tokens: 24576, tools: [Read, Write] }
  children: { max_concurrent_children: 12 }
  code-overridden: { code: from-yaml }
  # An empty list is a value, which clears the file's list; an absent one is not.
  no-tools: { tools: [] }
  yaml-only: { model: claude-sonnet-4-6 }
`).Agents
	if len(agents) != 7 {
		t.Errorf("%d agents, want the six files' and the yaml's own", len(agents))
	}
	for _, c := range []struct {
		name, field string
		got, want   any
	}{
		{"merged", "tier", agents["merged"].Tier, "low"},
		{"merged", "max_tokens", agents["merged"].MaxTokens, 24576},
		{"merged", "tools", agents["merged"].Tools, []string{"Read", "Write", "Skill", "Context"}},
		{"merged", "system prompt", agents["merged"].SystemPrompt, "prompt body\n"},
		{"alone", "tools", agents["alone"].Tools, []string{"Read", "Edit", "Skill", "Context"}},
		{"alone", "skills", agents["alone"].Skills, []string{"helper"}},
		{"alone", "system prompt", agents["alone"].SystemPrompt, "alone body\n"},
		{"alone", "max_concurrent_children", agents["alone"].MaxConcurrentChildren, 8},
		{"children", "max_concurrent_children", agents["children"].MaxConcurrentChildren, 12},
		{"code", "code", agents["code"].Code, "from-md"},
		{"code-overridden", "code", agents["code-overridden"].Code, "from-yaml"},
		{"no-tools", "tools", agents["no-tools"].Tools, []string{"Skill", "Context"}},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: %s = %v, want %v", c.name, c.field, c.got, c.want)
		}
	}
}

// The yaml's prompt wins whichever way each side gives it. The other source is
// cleared, or the agent would hold an inline prompt and a file, which is refused.
func TestDiscoverAgents_TheYAMLPromptReplacesTheFilesPrompt(t *testing.T) {
	for _, c := range []struct{ name, md, yaml string }{
		{"a prompt file over a body", "---\nname: doc\n---\nthe body\n", "system_prompt_file: wanted.md"},
		{"an inline prompt over a prompt file", "---\nname: doc\nsystem_prompt_file: other.md\n---\n", "system_prompt: the wanted prompt"},
	} {
		t.Run(c.name, func(t *testing.T) {
			agentsDir := t.TempDir()
			writeAgentMD(t, agentsDir, "doc", c.md)
			t.Setenv("LOOMCYCLE_AGENTS_ROOT", agentsDir)
			cfg, err := loadDir(t, map[string]string{
				"wanted.md": "the wanted prompt",
				"other.md":  "the other prompt",
				"c.yaml":    yamlDefaults + "agents: { doc: { " + c.yaml + " } }\n",
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Agents["doc"].SystemPrompt; got != "the wanted prompt" {
				t.Errorf("SystemPrompt = %q, want the yaml's", got)
			}
		})
	}
}

// The merged agent is checked like any other: here the file pins a model and
// the yaml adds a tier, which exclude each other.
func TestDiscoverAgents_TheMergedAgentIsValidated(t *testing.T) {
	dir := t.TempDir()
	writeAgentMD(t, dir, "conflict", "---\nname: conflict\nprovider: anthropic\nmodel: claude-sonnet-4-6\n---\nbody\n")
	t.Setenv("LOOMCYCLE_AGENTS_ROOT", dir)
	refuseYAML(t, yamlDefaults+"agents: { conflict: { tier: low } }\n", "conflict", "tier")
}

// Agents are discovered with no config file at all. The load once did this
// inside `if path != ""`, and a deployment made only of agent files had none.
func TestDiscoverAgents_WithNoConfigFile(t *testing.T) {
	dir := t.TempDir()
	writeAgentMD(t, dir, "solo", "---\nname: solo\nprovider: anthropic\nmodel: claude-sonnet-4-6\n---\nsolo body\n")
	t.Setenv("LOOMCYCLE_AGENTS_ROOT", dir)
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Agents) != 1 || cfg.Agents["solo"].SystemPrompt != "solo body\n" {
		t.Errorf("agents = %+v, want solo with its body", cfg.Agents)
	}
}
