package config

import (
	"reflect"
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
			refuseYAML(t, yamlDefaults+"agents:\n  reader:\n    tools: "+tc.tools+"\n    tool_modes: "+tc.modes+"\n", append(tc.want, `"reader"`)...)
		})
	}
}

// Both modes reach the agent as written; no_delete (WP-5 part A) is for the
// tools that hold something to delete.
func TestLoad_ToolModesReachTheAgent(t *testing.T) {
	cfg := mustLoadYAML(t, yamlDefaults+`agents:
  reader: { tools: [Document, Path], tool_modes: {Document: read, Path: read} }
  keeper: { tools: [Document, Memory], tool_modes: {Document: no_delete, Memory: no_delete} }
`)
	for name, want := range map[string]map[string]string{
		"reader": {"Document": ToolModeRead, "Path": ToolModeRead},
		"keeper": {"Document": ToolModeNoDelete, "Memory": ToolModeNoDelete},
	} {
		if got := cfg.Agents[name].ToolModes; !reflect.DeepEqual(got, want) {
			t.Errorf("%s tool_modes = %v, want %v", name, got, want)
		}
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
