package config

import (
	"strings"
	"testing"
)

// Each malformed tool_modes is refused at load, with a message naming the agent
// and what is wrong. Ignored instead, a mode on the wrong tool (or a misspelt
// one) would boot an agent the operator believes is read-only and is not.
func TestLoad_RefusesAMalformedToolMode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools string
		modes string
		want  []string
	}{
		{"a tool that takes no mode", "[Document, HTTP]", "{HTTP: read}", []string{`"HTTP"`, "cannot be given a mode", "Document, Memory, Path"}},
		{"read on a tool that takes only no_delete", "[Memory]", "{Memory: read}", []string{"tool_modes.Memory", `"read"`, `"no_delete"`}},
		{"no_delete on a tool that takes only read", "[Path]", "{Path: no_delete}", []string{"tool_modes.Path", `"no_delete"`, `"read"`}},
		{"an unknown mode", "[Document]", "{Document: readonly}", []string{"tool_modes.Document", `"readonly"`, `"read"`}},
		{"a write mode", "[Path]", "{Path: write}", []string{"tool_modes.Path", `"write"`}},
		{"a tool not in tools", "[Path]", "{Document: read}", []string{"tool_modes.Document", "not in tools"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadYAMLString(t, `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  reader:
    model: claude-sonnet-4-6
    tools: `+tc.tools+`
    tool_modes: `+tc.modes+`
`)
			if err == nil {
				t.Fatal("expected the load to be refused")
			}
			for _, want := range append([]string{`"reader"`}, tc.want...) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error does not mention %q: %v", want, err)
				}
			}
		})
	}
}

func TestLoad_ToolModesReachTheAgent(t *testing.T) {
	cfg, err := loadYAMLString(t, `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  reader:
    model: claude-sonnet-4-6
    tools: [Document, Path]
    tool_modes: {Document: read, Path: read}
`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got := cfg.Agents["reader"].ToolModes
	if got["Document"] != ToolModeRead || got["Path"] != ToolModeRead || len(got) != 2 {
		t.Fatalf("tool_modes = %v, want Document and Path read", got)
	}
}

func TestValidateToolModes_GrantFollowsTheToolsGlob(t *testing.T) {
	if err := ValidateToolModes(map[string]string{"Document": "read"}, []string{"Doc*"}); err != nil {
		t.Fatalf("a glob granting Document should accept its mode: %v", err)
	}
	if err := ValidateToolModes(nil, nil); err != nil {
		t.Fatalf("absent tool_modes refused: %v", err)
	}
}

// no_delete (WP-5 part A) is accepted on Document and Memory and reaches the
// agent as written.
func TestLoad_NoDeleteModeReachesTheAgent(t *testing.T) {
	cfg, err := loadYAMLString(t, `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  keeper:
    model: claude-sonnet-4-6
    tools: [Document, Memory]
    tool_modes: {Document: no_delete, Memory: no_delete}
`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got := cfg.Agents["keeper"].ToolModes
	if got["Document"] != ToolModeNoDelete || got["Memory"] != ToolModeNoDelete || len(got) != 2 {
		t.Fatalf("tool_modes = %v, want Document and Memory no_delete", got)
	}
}

// The stricter of two modes is the narrower grant: read beats no_delete beats
// the whole tool.
func TestStricterToolMode_ReadBeatsNoDeleteBeatsWhole(t *testing.T) {
	for _, tc := range []struct{ a, b, want string }{
		{"", "", ""},
		{"", ToolModeNoDelete, ToolModeNoDelete},
		{ToolModeNoDelete, "", ToolModeNoDelete},
		{ToolModeNoDelete, ToolModeRead, ToolModeRead},
		{ToolModeRead, ToolModeNoDelete, ToolModeRead},
	} {
		if got := StricterToolMode(tc.a, tc.b); got != tc.want {
			t.Errorf("StricterToolMode(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}
