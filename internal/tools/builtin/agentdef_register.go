package builtin

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// JudgeRegistration decides whether the caller on ctx may replace or remove the
// live registration of name in tenantID, and returns that registration: nil
// when there is none, and nothing to judge. The write that follows names the
// row judged, so a registration made meanwhile is not taken for it.
//
//   - An operator may change any registration of its tenant.
//   - A member, and an isolated user, may change only one it made itself, by
//     the same rule as its promotes (classifyHolder). One that records nobody,
//     or was made before the record existed, is not a member's.
//   - A registration with no tenant is the shared tier's, which every tenant's
//     runs resolve: only an admin, or a server with no sign-in, writes there.
//
// The refusal never says whose the registration is.
func JudgeRegistration(ctx context.Context, st store.Store, tenantID, name string) (*store.DynamicAgent, error) {
	p, ok := auth.PrincipalFromContext(ctx)
	if tenantID == "" && ok && !p.Legacy && !auth.HasScope(p.Scopes, auth.ScopeAdmin) {
		return nil, ErrRegistrationHeld
	}
	row, err := st.DynamicAgentGet(ctx, tenantID, name)
	switch {
	case isNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read who registered agent %q: %w", name, err)
	}
	if h := heldFromCaller(registrantCtx(ctx, tenantID), row.Creator); h != holderCaller {
		return nil, ErrRegistrationHeld
	}
	return &row, nil
}

// ErrRegistrationHeld is JudgeRegistration's refusal.
var ErrRegistrationHeld = errors.New("only an operator, or the user who registered it, may replace or unregister it")

// AgentRegistrant is the caller on ctx, as a registration in tenantID records
// it.
func AgentRegistrant(ctx context.Context, tenantID string) store.DefPromoter {
	return tools.AuthorDefPromoter(registrantCtx(ctx, tenantID))
}

// registrantCtx stamps the caller's tier in tenantID: register_agent and unregister_agent
// are never a run's own calls, and an unstamped ctx reads as a run.
func registrantCtx(ctx context.Context, tenantID string) context.Context {
	p, ok := auth.PrincipalFromContext(ctx)
	return tools.WithCallerTier(ctx, tools.TierForPrincipal(p, ok, tenantID))
}

// CheckRegisteredAgent holds a register_agent definition to what an AgentDef
// create is held to, for the caller on ctx: a run resolves a registered agent
// exactly as a defined one (lookup.Agent), with its own crypto, statement
// method, evaluation, git and webhook grants. The operator plane is not narrowed; any
// other caller is judged by the member ceiling, and may not take a name an
// operator's agent holds (operatorHoldsAgentName: the tenant's or the shared
// tier's operator version, or a static agent) or any definition of its tenant
// or the shared tier holds: a tenant's registered agent resolves before its
// definitions and the static agents, so it would take over every run of that
// name, a schedule's included. tools is the list after the
// privileged-tool strip, which is what is stored.
func CheckRegisteredAgent(ctx context.Context, cfg *config.Config, st store.Store, req connector.RegisterAgentRequest, toolNames []string) error {
	// A registered agent's prompt is authored here, so it is held to the
	// {{help:<topic>}} rule every authored prompt is — on the operator plane
	// too, since it is a question of what renders, not of authority.
	if err := config.ValidateHelpPlaceholders(req.SystemPrompt); err != nil {
		return fmt.Errorf("system_prompt: %w", err)
	}
	p, _ := auth.PrincipalFromContext(ctx)
	ctx = registrantCtx(ctx, p.TenantID)
	if tools.IsOperatorPlane(ctx) {
		return nil
	}
	unavailable := fmt.Errorf("agent name %q is not available; choose a different name", req.Name)
	if held, err := operatorHoldsAgentName(ctx, cfg, st, p.TenantID, req.Name); err != nil {
		return err
	} else if held {
		return unavailable
	}
	// Beyond the operator's: any definition of the name in the tenant or the
	// shared tier, a member's included — a registration would shadow it too.
	if st != nil {
		rows, err := st.AgentDefListByName(ctx, req.Name)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.TenantID == p.TenantID || r.TenantID == "" {
				return unavailable
			}
		}
	}
	a := &AgentDef{Store: st, Cfg: cfg}
	return a.checkCapabilityCeiling(ctx, req.Name, mergedDef{
		Provider:         req.Provider,
		Tools:            toolNames,
		MemoryScopes:     req.MemoryScopes,
		Channels:         req.Channels,
		EvaluationScopes: req.EvaluationScopes,
		Interruption:     req.Interruption,
		CryptoScopes:     req.CryptoScopes,
		RestoreScopes:    req.RestoreScopes,
		ReleaseScopes:    req.ReleaseScopes,
		ToolModes:        req.ToolModes,
		GitRemote:        req.GitRemote,
		DocumentSync:     req.DocumentSync,
		Workspace:        req.Workspace,
		StatementMethods: req.StatementMethods,
		Webhooks:         req.Webhooks,
	}, nil)
}
