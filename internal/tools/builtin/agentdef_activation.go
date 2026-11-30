package builtin

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// operatorHoldsAgentName reports whether a run of name in tenantID resolves,
// among the definitions (lookup.Agent's static and substrate tiers), to an
// operator's agent: the tenant's active version when there is one, else the
// static agent, else the shared tier's active version. register_agent asks it
// (RFC FY Part B); the member promote guard asks who holds the name instead
// (memberPromoteGuard, RFC HP). A store fault is returned: the caller refuses.
func operatorHoldsAgentName(ctx context.Context, cfg *config.Config, st store.Store, tenantID, name string) (bool, error) {
	if st != nil && tenantID != "" {
		active, err := st.AgentDefGetActive(ctx, tenantID, name)
		switch {
		case err == nil:
			return active.OperatorAuthored, nil
		case !isNotFound(err):
			return false, err
		}
	}
	if cfg != nil {
		if _, static := cfg.Agents[name]; static {
			return true, nil
		}
	}
	if st == nil {
		return false, nil
	}
	shared, err := st.AgentDefGetActive(ctx, "", name)
	switch {
	case err == nil:
		return shared.OperatorAuthored, nil
	case isNotFound(err):
		return false, nil
	}
	return false, err
}

// staticAgent reports a static or bundled agent of name (the operator's yaml
// and presets), which a member's promote may not take over (RFC HP D4).
func (a *AgentDef) staticAgent(name string) bool {
	if a.Cfg == nil {
		return false
	}
	_, ok := a.Cfg.Agents[name]
	return ok
}

// guardRetireOfActive holds retiring the tenant's ACTIVE version to the
// promote guard: AgentDefSetRetired clears the pointer, after which nobody
// holds the name and the next create takes it, so a retire would otherwise
// launder a colleague's name into a free one (RFC HP §1). Retiring a version
// that is not active moves nothing and is not narrowed.
func (a *AgentDef) guardRetireOfActive(ctx context.Context, row store.AgentDefRow) error {
	active, err := a.Store.AgentDefGetActive(ctx, row.TenantID, row.Name)
	switch {
	case isNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("retire: %w", err)
	case active.DefID != row.DefID:
		return nil
	}
	return memberPromoteGuard(ctx, a.Store, defFamilyAgent, a.staticAgent, "retire", row.TenantID, row.Name)
}
