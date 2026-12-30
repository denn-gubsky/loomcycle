package builtin

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const agentHooksFromRun = "an agent's hooks cannot be changed from inside a run; an operator attaches them through the operator surfaces"

// hooksHeldInService refuses a write, from inside a run, after which a run of
// the agent name in tenantID could have other hooks than the version in service
// gives it now. next is the definition being written or promoted, nil for a
// write that leaves none in service (retire).
//
// checkHooks alone does not hold that: it compares with the parent, which a
// run picks, and a create has none. Nor does memberPromoteGuard, which lets a
// run take a name that a run of the same subject promoted, whoever wrote that
// version and its hooks.
//
// An agent in service without hooks holds nothing: a run may promote a version
// to which an operator attached some.
func (a *AgentDef) hooksHeldInService(ctx context.Context, op, tenantID, name string, next *mergedDef) error {
	if tools.RunID(ctx) == "" {
		return nil
	}
	inService, err := a.agentsInService(ctx, tenantID, name)
	if err != nil {
		return fmt.Errorf("%s: could not read the version of agent %q in service, whose hooks a run must keep: %w; try again", op, name, err)
	}
	for _, was := range inService {
		if noHooks(was.Hooks, was.ToolHooks) {
			continue
		}
		if next == nil {
			return fmt.Errorf("%s: agent %q has hooks, and this would leave no version of it in service: %s", op, name, agentHooksFromRun)
		}
		if !sameHookSets(next.Hooks, next.ToolHooks, was.Hooks, was.ToolHooks) {
			return fmt.Errorf("%s: the version of agent %q in service has other hooks: %s", op, name, agentHooksFromRun)
		}
	}
	return nil
}

// agentsInService is what a run of name gets now, and the tenant's own active
// version when a register_agent row stands before it: that version is back in
// service when the registration ends.
func (a *AgentDef) agentsInService(ctx context.Context, tenantID, name string) ([]config.AgentDef, error) {
	var out []config.AgentDef
	def, ok, err := lookup.AgentChecked(ctx, a.Store, a.Cfg, tenantID, name)
	if err != nil {
		return nil, err
	}
	if ok {
		out = append(out, def)
	}
	active, err := a.Store.AgentDefGetActive(ctx, tenantID, name)
	switch {
	case isNotFound(err):
		return out, nil
	case err != nil:
		return nil, err
	}
	if active.Retired {
		return out, nil
	}
	if own, ok := lookup.AgentFromDefRow(active); ok {
		out = append(out, own)
	}
	return out, nil
}

// hooksHeldOnRetire is hooksHeldInService for retiring or un-retiring one
// version, which changes what is in service only when the pointer is on it.
func (a *AgentDef) hooksHeldOnRetire(ctx context.Context, row store.AgentDefRow, retired bool) error {
	if tools.RunID(ctx) == "" {
		return nil
	}
	active, err := a.Store.AgentDefGetActive(ctx, row.TenantID, row.Name)
	switch {
	case isNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("retire: %w; try again", err)
	case active.DefID != row.DefID:
		return nil
	}
	return a.hooksHeldByRow(ctx, "retire", row.TenantID, row, retired)
}

// hooksHeldByRow is hooksHeldInService for a write that leaves the active
// pointer on a stored version. A retired one is not served even so.
func (a *AgentDef) hooksHeldByRow(ctx context.Context, op, tenantID string, row store.AgentDefRow, retired bool) error {
	if retired {
		return a.hooksHeldInService(ctx, op, tenantID, row.Name, nil)
	}
	var next mergedDef
	if err := json.Unmarshal(row.Definition, &next); err != nil {
		return fmt.Errorf("%s: parse definition: %w", op, err)
	}
	return a.hooksHeldInService(ctx, op, tenantID, row.Name, &next)
}
