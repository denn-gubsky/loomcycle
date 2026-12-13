package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/policy"
)

// agentdef_toolmodes.go — tool_modes (RFC GL) on AgentDef create and fork.
//
// A mode narrows a tool grant, so the two authoring rules are the two a
// narrowing marker already has here. The modes are ordered, read narrower
// than no_delete narrower than the whole tool (config.StricterToolMode); a
// "removal" below is any change to a wider mode.
//
//   - a fork may add or tighten a mode and may not remove or widen one
//     (forkToolModes), as a fork may make an agent no-trace or lock its
//     overrides and may not undo either. Widening it widens what every run of
//     the lineage can do to the store.
//   - a run may not author an agent holding a tool in a wider mode than it
//     holds itself (ceilToolModes): the capability ceiling every other
//     authority field is held to. Otherwise a read-only or no_delete agent
//     able to author agents could mint a writer or a deleter and spawn it.

// forkToolModes refuses a fork whose merged tool_modes drops or widens a mode
// its parent (or the operator's static definition of the agent) held.
func forkToolModes(name string, merged mergedDef, before map[string]string) error {
	for _, tool := range sortedModeTools(before) {
		if held := before[tool]; !config.ToolModeWithin(merged.ToolModes[tool], held) {
			return fmt.Errorf("AgentDef tool: a fork cannot remove the %s mode of %s on %q (tool_modes.%s: %s); keep it in tool_modes, "+
				"or have an operator create the agent anew", held, tool, name, tool, held)
		}
	}
	return nil
}

// admitToolModesChange refuses a version of name that would drop or widen a
// mode the lineage holds now: its active version's, its newest version's (a retire
// clears the active pointer) or the operator's static definition's. Checked on
// create, fork and promote, so promoting an older whole version or forking one
// pinned by def_id cannot drop it either; forkToolModes only sees the parent.
// Only the operator plane may lift a mode (tools.IsOperatorPlane: an
// off-run operator call, never a run and never a tenant operator). A version
// that no longer grants the tool is not refused: it holds less.
func (a *AgentDef) admitToolModesChange(ctx context.Context, op, tenant, name string, def mergedDef) error {
	held, err := lineageToolModes(ctx, a.Store, tenant, name)
	if err != nil {
		return fmt.Errorf("%s: reading the tool modes of %q: %w", op, name, err)
	}
	if static, ok := a.Cfg.Agents[name]; ok {
		held = unionToolModes(held, static.ToolModes)
	}
	return refuseDroppedReadModes(ctx, op, name, def, held)
}

// refuseDroppedReadModes refuses def when it grants a tool held holds in a
// mode without that mode or a stricter one, unless the caller is the operator
// plane.
func refuseDroppedReadModes(ctx context.Context, op, name string, def mergedDef, held map[string]string) error {
	for _, tool := range sortedModeTools(held) {
		if config.ToolModeWithin(def.ToolModes[tool], held[tool]) || !grantsTool(def.Tools, tool) {
			continue
		}
		if tools.IsOperatorPlane(ctx) {
			continue
		}
		return fmt.Errorf("%s: %q holds %s in %s mode (tool_modes.%s: %s), and only an operator may remove that; keep it in this version",
			op, name, tool, held[tool], tool, held[tool])
	}
	return nil
}

// lineageToolModes is the modes name holds in tenant now: its active
// version's and its newest version's. When the tenant has no active version of
// its own, its runs resolve the shared ("") tier's (lookup.Agent), so that
// lineage's modes count as well — the rule overrideLockedLineage applies to
// the override lock. A tenant's first version of the name would otherwise
// replace a shared read-mode agent without the mode.
func lineageToolModes(ctx context.Context, st store.Store, tenant, name string) (map[string]string, error) {
	held, hasActive, err := toolModesIn(ctx, st, tenant, name)
	if err != nil || hasActive || tenant == "" {
		return held, err
	}
	shared, _, err := toolModesIn(ctx, st, "", name)
	if err != nil {
		return nil, err
	}
	return unionToolModes(held, shared), nil
}

// toolModesIn is lineageToolModes for one tenant's rows, and whether that
// tenant has an active version.
func toolModesIn(ctx context.Context, st store.Store, tenant, name string) (held map[string]string, hasActive bool, err error) {
	var nf *store.ErrNotFound
	active, err := st.AgentDefGetActive(ctx, tenant, name)
	switch {
	case err == nil:
		hasActive = true
		m, perr := defToolModes(active.Definition)
		if perr != nil {
			return nil, false, perr
		}
		held = unionToolModes(held, m)
	case !errors.As(err, &nf):
		return nil, false, err
	}
	rows, err := st.AgentDefListByName(ctx, name) // newest first
	if err != nil {
		return nil, false, err
	}
	for _, r := range rows {
		if r.TenantID != tenant {
			continue
		}
		m, perr := defToolModes(r.Definition)
		if perr != nil {
			return nil, false, perr
		}
		return unionToolModes(held, m), hasActive, nil
	}
	return held, hasActive, nil
}

// defToolModes is a stored agent definition's tool_modes. A definition that
// does not parse cannot be shown to hold no mode, so it is an error.
func defToolModes(def json.RawMessage) (map[string]string, error) {
	var d struct {
		ToolModes map[string]string `json:"tool_modes"`
	}
	if err := json.Unmarshal(def, &d); err != nil {
		return nil, err
	}
	return d.ToolModes, nil
}

// unionToolModes is every tool either map gives a mode, the stricter mode
// winning.
func unionToolModes(a, b map[string]string) map[string]string {
	out := maps.Clone(a)
	if out == nil {
		out = map[string]string{}
	}
	for tool, mode := range b {
		out[tool] = config.StricterToolMode(out[tool], mode)
	}
	return out
}

// ceilToolModes holds the new definition to the author's own tool modes: a
// tool the author holds in a mode is granted to the new agent in that mode or
// a stricter one. Unlike the other capability fields, what the forked version held is no
// exemption: a fork may pin any older version by def_id, so it would let a
// read-mode author mint a whole-tool version from one.
func ceilToolModes(ctx context.Context, def mergedDef, _ *mergedDef, held string) error {
	authorModes := tools.PolicyOf(ctx).ToolModes
	for _, tool := range sortedModeTools(authorModes) {
		mode := authorModes[tool]
		if !grantsTool(def.Tools, tool) || config.ToolModeWithin(def.ToolModes[tool], mode) {
			continue
		}
		have := "whole"
		if m := def.ToolModes[tool]; m != "" {
			have = "in " + m + " mode"
		}
		return fmt.Errorf("tool_modes: the new agent would hold %s %s, which is not within %s grant (%s in %s mode). "+
			"A new agent can only be granted authority its author holds: set tool_modes {%s: %s}, drop %s from tools, "+
			"or ask an operator to author this agent", tool, have, held, tool, mode, tool, mode, tool)
	}
	return nil
}

// grantsTool reports whether a raw tools declaration grants tool, the way the
// runtime grants it (an exact name or a trailing-* glob).
func grantsTool(declared []string, tool string) bool {
	set := make(map[string]bool, len(declared))
	for _, t := range declared {
		set[t] = true
	}
	return policy.Matches(tool, set)
}

func sortedModeTools(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
