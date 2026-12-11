package main

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// The chat agents read the web and hold Document and Memory over the user and
// tenant scopes: one hostile page could have them delete the owner's documents,
// memory keys and SQL tables (F-6). They hold both tools in no_delete mode
// (WP-5 part A, ruling R5(b)), so a delete is refused before the tool runs.
func TestChatBundle_ChatAgentsHoldDocumentAndMemoryInNoDeleteMode(t *testing.T) {
	t.Setenv("LOOMCYCLE_SKILLS_ROOT", "")
	cfg, err := config.LoadLayers(layersFor(t, "base", "chat")...)
	if err != nil {
		t.Fatalf("base + chat: %v", err)
	}
	for _, name := range []string{"chat/medium", "chat/local", "chat/local-small"} {
		a, ok := cfg.Agents[name]
		if !ok {
			t.Errorf("%s is not declared", name)
			continue
		}
		for _, tool := range []string{"Document", "Memory"} {
			if got := a.ToolModes[tool]; got != config.ToolModeNoDelete {
				t.Errorf("%s tool_modes.%s = %q, want %q", name, tool, got, config.ToolModeNoDelete)
			}
		}
	}
}
