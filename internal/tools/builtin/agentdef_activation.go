package builtin

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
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

// memberPromoteGuard is the family guard, and the registration's: runs resolve
// a register_agent row of the tenant before any version of the name
// (lookup.Agent), so a version made active under it would run once it ends.
// Every op that puts a version in service asks it. Retiring does not, so it
// asks the family guard alone. The operator's own off-run call is not narrowed.
func (a *AgentDef) memberPromoteGuard(ctx context.Context, op, tenantID, name string) error {
	if err := memberPromoteGuard(ctx, a.Store, defFamilyAgent, a.staticAgent, op, tenantID, name); err != nil || tools.IsOperatorPlane(ctx) {
		return err
	}
	h, err := a.registrationHolder(ctx, tenantID, name)
	switch {
	case err != nil:
		return fmt.Errorf("%s: %w", op, err)
	case h == holderUnknown:
		// Whoever registered it, the caller included: runs resolve the
		// registration, so there is nothing to hold until it is gone.
		return fmt.Errorf("%s: an agent is registered under the name %q; unregister it, or create or fork without promote", op, name)
	case h != holderNobody:
		return errHeld(op, defFamilyAgent, name, h)
	}
	return nil
}

// registrationHolder is who holds the agent name by a live register_agent row,
// for a caller the family guard passed; holderNobody when there is none that
// binds it.
//
//   - A row of the tenant binds whoever registered it too, so its holder is
//     given as unknown, as for the agent's credentials
//     (CredentialDef.agentHolder): the version would run only once the
//     registration ends, when nobody may still want it to. An
//     operator's run is not narrowed. Nor is one that records nobody, but only
//     while no sign-in is configured: with one, that run counts as no
//     operator's, as it does for a credential.
//   - A row of the shared tier is an operator's, as a shared version is (D4),
//     and binds every run, a tenant operator's too: it is not that operator's
//     tier. It counts only while the tenant has no version of its own, which
//     runs resolve before it.
func (a *AgentDef) registrationHolder(ctx context.Context, tenantID, name string) (nameHolder, error) {
	if !callerIsOperator(ctx, a.AuthConfigured) {
		if registered, err := registeredAgent(ctx, a.Store, tenantID, name); err != nil || registered {
			return holderUnknown, err
		}
	}
	if tenantID == "" {
		return holderNobody, nil
	}
	if registered, err := registeredAgent(ctx, a.Store, "", name); err != nil || !registered {
		return holderNobody, err
	}
	_, own, err := activeDefPromoter(ctx, a.Store, defFamilyAgent, tenantID, name)
	if err != nil || own {
		return holderNobody, err
	}
	return holderOperator, nil
}

// registeredAgent reports a live register_agent row of name in tenantID.
func registeredAgent(ctx context.Context, st store.Store, tenantID, name string) (bool, error) {
	_, err := st.DynamicAgentGet(ctx, tenantID, name)
	switch {
	case err == nil:
		return true, nil
	case isNotFound(err):
		return false, nil
	}
	return false, fmt.Errorf("read whether agent %q is registered: %w", name, err)
}
