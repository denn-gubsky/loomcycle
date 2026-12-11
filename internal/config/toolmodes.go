package config

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ToolModeRead narrows a tool to its read operations.
const ToolModeRead = "read"

// ToolModeNoDelete narrows a tool to every operation except the ones that
// delete stored data (WP-5 part A, F-6): writes and overwrites still run, a
// delete is refused before the tool runs.
const ToolModeNoDelete = "no_delete"

// ToolModeTools is the closed set of tools a tool_modes entry may name, with
// the modes each accepts, strictest first. A mode is accepted on a tool only
// together with the tool's classification of its calls (the tool package's
// ModalTool for read, DeleteClassifier for no_delete), so the dispatcher can
// refuse a call before the tool runs: a mode on a tool that cannot classify
// its calls would refuse every call.
var ToolModeTools = map[string][]string{
	"Document": {ToolModeRead, ToolModeNoDelete},
	"Path":     {ToolModeRead},
	"Memory":   {ToolModeNoDelete},
}

// toolModeRank orders the modes by how much they narrow: the whole tool (no
// mode) 0, no_delete 1, read 2. An unknown mode ranks above every known one,
// so it is never replaced by a wider one; the loader refuses it anyway.
func toolModeRank(mode string) int {
	switch mode {
	case "":
		return 0
	case ToolModeNoDelete:
		return 1
	case ToolModeRead:
		return 2
	}
	return 3
}

// StricterToolMode is the narrower of two modes of one tool: read over
// no_delete over the whole tool. Where two modes meet — a parent's and a
// child's, the operator's and a tenant's version, the author's and the agent
// it writes — the stricter one holds.
func StricterToolMode(a, b string) string {
	if toolModeRank(b) > toolModeRank(a) {
		return b
	}
	return a
}

// ToolModeWithin reports whether mode narrows a tool at least as much as
// floor: a definition holding mode is within an author or a lineage holding
// floor.
func ToolModeWithin(mode, floor string) bool {
	return toolModeRank(mode) >= toolModeRank(floor)
}

// StrictestToolMode is the narrowest mode tool accepts, "" for a tool that
// takes no mode.
func StrictestToolMode(tool string) string {
	if modes := ToolModeTools[tool]; len(modes) > 0 {
		return modes[0]
	}
	return ""
}

// ValidateToolModes refuses a tool_modes map that names a tool outside
// ToolModeTools, a mode that tool does not accept, or a tool the agent's
// `tools` does not grant. tools is the agent's raw tool declaration; a tool is granted when
// it matches an entry the way the runtime grants it (an exact name, or a
// trailing-* prefix glob).
//
// A mode on an ungranted tool is refused rather than ignored: it narrows
// nothing, and the operator who wrote it believed it did.
func ValidateToolModes(modes map[string]string, tools []string) error {
	if len(modes) == 0 {
		return nil
	}
	names := make([]string, 0, len(modes))
	for name := range modes {
		names = append(names, name)
	}
	if err := ValidateToolModeNames(modes); err != nil {
		return err
	}
	sort.Strings(names) // a stable first error across runs
	for _, name := range names {
		if !ToolDeclared(name, tools) {
			return fmt.Errorf("tool_modes.%s: %s is not in tools, so the mode narrows nothing; add %s to tools or drop the mode", name, name, name)
		}
	}
	return nil
}

// toolModeToolNames renders ToolModeTools for an error message, derived from
// the set so the message cannot fall behind it.
func toolModeToolNames() string {
	names := make([]string, 0, len(ToolModeTools))
	for n := range ToolModeTools {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// ValidateToolModeNames is ValidateToolModes without the check against tools:
// each entry names a tool that can take a mode, and a mode that tool accepts. The
// AgentDef overlay is judged by it alone, before it is merged with the
// definition it forks; the merged result is then judged in full.
func ValidateToolModeNames(modes map[string]string) error {
	names := make([]string, 0, len(modes))
	for name := range modes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, ok := ToolModeTools[name]; !ok {
			return fmt.Errorf("tool_modes: %q cannot be given a mode (only %s can)", name, toolModeToolNames())
		}
		if mode := modes[name]; !slices.Contains(ToolModeTools[name], mode) {
			return fmt.Errorf("tool_modes.%s: unknown mode %q (want %s)", name, mode, quotedModes(ToolModeTools[name]))
		}
	}
	return nil
}

// quotedModes renders a tool's accepted modes for an error message.
func quotedModes(modes []string) string {
	q := make([]string, len(modes))
	for i, m := range modes {
		q[i] = strconv.Quote(m)
	}
	return strings.Join(q, " or ")
}

// ToolDeclared reports whether a raw tools declaration grants tool: an exact
// entry, or a trailing-* prefix glob. It is the rule the runtime grants tools
// by (internal/tools/policy.Matches), restated here because config sits below
// that package in the layers and may not import it; a test in the builtin
// package holds the two to the same answers.
func ToolDeclared(tool string, declared []string) bool {
	for _, d := range declared {
		if d == tool || (strings.HasSuffix(d, "*") && strings.HasPrefix(tool, d[:len(d)-1])) {
			return true
		}
	}
	return false
}
