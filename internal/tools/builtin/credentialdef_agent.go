package builtin

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// refuseAgentWrite holds a member's run, in every access-control mode, to the
// agent-scope credentials of agents that member holds.
//
// An agent-scope credential resolves before the user's own and the tenant's,
// for everyone who runs the agent. So a member running a shared agent that
// holds this tool could store ANTHROPIC_API_KEY there, and every other user's
// run would send that member's value.
//
// Whose the agent is, is what the promote guard reads (nameHolderOf), but only
// a member's own promote outside a run counts (AgentDef.HoldsAgent). A static,
// bundled or shared-tier agent is an operator's. The member baseline allows
// `manage` on every agent credential, so it cannot be the answer here; a rule
// somebody wrote is honoured.
//
// Off a run, scope agent is the transport's own synthetic name, which no run
// resolves, so there is nothing to hold.
func (c *CredentialDef) refuseAgentWrite(ctx context.Context, in credentialDefInput, tenantID, scope, agent string) (tools.Result, bool) {
	if !credentialOpWrites(in.Op) || !c.heldToAgent(ctx, scope) {
		return tools.Result{}, false
	}
	if agentWriteRule(ctx, tenantID, agent, in.Name) {
		return tools.Result{}, false
	}
	holder, err := c.agentHolder(ctx, tenantID, agent)
	if err != nil {
		return errFrom(in.Op+": "+err.Error(), err), true
	}
	if holder == holderCaller {
		return tools.Result{}, false
	}
	return errPermission(fmt.Sprintf("%s: agent %q is held by %s, and its credentials are used in everyone's runs of it; a run changes them only for the agent's holder or an operator",
		in.Op, agent, holder.refusalWords()), agentWriteHint(ctx, in, holder)), true
}

// agentWriteRule reports whether a rule beside the member baseline lets the
// caller change the credential name of any agent it runs.
func agentWriteRule(ctx context.Context, tenantID, agent, name string) bool {
	eff := tools.CallerACL(ctx)
	return eff != nil && actsInTenant(eff, tenantID) &&
		authz.GrantsBeyond(ctx, eff, "manage", credentialACLResource("agent", agent, name), authz.BaselineMember)
}

// agentWriter is whom to store as the writer of a held run's agent
// credential, so that whom they lend it to and its user name do not pass to
// the value another writer stores over it.
// Nil for one a rule let it write: that authority is not the hold.
func agentWriter(ctx context.Context, id credential.Identity) *credential.Writer {
	owner := tools.AuthorACLOwner(ctx)
	if owner == nil || agentWriteRule(ctx, id.TenantID, id.ScopeID, id.Name) {
		return nil
	}
	return &credential.Writer{TenantID: owner.TenantID, Subject: owner.Subject}
}

// HoldsAgent reports whether w holds agent in tenantID as far as its
// credentials go: the agent is not a static one, and its active version was
// made active by w outside a run.
//
// A promote inside a run is not enough, though the promote guard reads it as
// that member's. A run may promote over any version a run promoted, whoever
// started that one (RFC HP addendum 2026-12-10, runPromoteHolder), so by it a
// member's run could take a colleague's run-made agent and then write what
// everyone's runs of it send.
//
// Nor is a promote enough while the name is registered (registeredAgent): the
// runs then execute the registered agent, not w's version.
func (a *AgentDef) HoldsAgent(ctx context.Context, tenantID, agent string, w credential.Writer) (bool, error) {
	if a.Store == nil {
		return false, fmt.Errorf("no definition store to read the holder of %q", agent)
	}
	// "" is the shared tier, an operator's.
	if tenantID == "" || a.staticAgent(agent) {
		return false, nil
	}
	if registered, err := a.registeredAgent(ctx, tenantID, agent); err != nil || registered {
		return false, err
	}
	p, found, err := activeDefPromoter(ctx, a.Store, defFamilyAgent, tenantID, agent)
	if err != nil || !found {
		return false, err
	}
	return p.Class == store.DefPromoterMember && p.Subject != nil && w.Subject != "" &&
		p.Subject.TenantID == w.TenantID && p.Subject.Subject == w.Subject, nil
}

// registeredAgent reports a live register_agent row of name in tenantID. A run
// resolves it before the tenant's active version (lookup.Agent), and it records
// nobody who registered it, so no member holds the name while it is there.
func (a *AgentDef) registeredAgent(ctx context.Context, tenantID, name string) (bool, error) {
	_, err := a.Store.DynamicAgentGet(ctx, tenantID, name)
	switch {
	case err == nil:
		return true, nil
	case isNotFound(err):
		return false, nil
	}
	return false, fmt.Errorf("read whether agent %q is registered: %w", name, err)
}

// heldToAgent reports whether the caller is one refuseAgentWrite holds: a run
// that is not an operator's, writing its agent's scope. Such a run never takes
// over a credential an operator placed for the agent either, even when it may
// write the agent's others.
func (c *CredentialDef) heldToAgent(ctx context.Context, scope string) bool {
	return scope == "agent" && !tools.IsOffRunPlane(ctx) && !c.callerIsOperator(ctx)
}

// agentHolder reads who holds agent, from the caller's side. With no agent
// definitions to read it errors, and the caller refuses.
func (c *CredentialDef) agentHolder(ctx context.Context, tenantID, agent string) (nameHolder, error) {
	if c.AgentDefs == nil {
		return holderUnknown, fmt.Errorf("no agent definitions to read the holder of %q", agent)
	}
	// Before the tenant's own version: a name the operator ships is the
	// operator's, as it is for a promote inside a run (runPromoteHolder).
	if c.AgentDefs.staticAgent(agent) {
		return holderOperator, nil
	}
	if c.AgentDefs.Store == nil {
		return holderUnknown, fmt.Errorf("no definition store to read the holder of %q", agent)
	}
	if registered, err := c.AgentDefs.registeredAgent(ctx, tenantID, agent); err != nil || registered {
		return holderUnknown, err
	}
	h, err := nameHolderOf(ctx, c.AgentDefs.Store, defFamilyAgent, c.AgentDefs.staticAgent, tenantID, agent)
	if err != nil || h != holderCaller {
		return h, err
	}
	owner := tools.AuthorACLOwner(ctx)
	if owner == nil {
		return holderUnknown, nil
	}
	holds, err := c.AgentDefs.HoldsAgent(ctx, tenantID, agent, credential.Writer{TenantID: owner.TenantID, Subject: owner.Subject})
	switch {
	case err != nil:
		return holderUnknown, err
	case !holds:
		return holderRun, nil
	}
	// A run held to someone else's rules too (a webhook that acts as its user)
	// is only as free as each of them: nobody writes to a holder's agent by
	// acting as the holder.
	if eff := tools.CallerACL(ctx); eff != nil {
		if !actsInTenant(eff, tenantID) {
			return holderUnknown, nil
		}
		for _, o := range eff.HeldTo() {
			same := o.TenantID == eff.Subject.TenantID && o.Subject == eff.Subject.ID
			if !same && !isOperatorRef(o) {
				return holderAMember, nil
			}
		}
	}
	return holderCaller, nil
}

// agentWriteHint says where the caller can put what it was refused.
func agentWriteHint(ctx context.Context, in credentialDefInput, holder nameHolder) string {
	switch {
	case namesNoCaller(ctx):
		return "Nothing records who started this run, so it does not count as an operator's or the holder's. Ask an operator to place the credential for the agent outside a run (scope_id)."
	case holder == holderRun:
		return "A version made active inside a run holds the agent for nobody. Its promoter may promote it outside a run and then hold it; until then ask an operator, or pass scope \"user\" for a secret of the user's own."
	case in.Op == "create" && (in.Usage == "" || in.Usage == "secret"):
		return "Pass scope \"user\" to store it as the user's own: that user's runs find it after a credential of the agent's and before one lent to the agent or the tenant's. For everyone's runs of the agent, ask an operator to place it."
	case in.Op == "delete" || in.Op == "set_lend_to":
		return "Ask the agent's holder or an operator. A credential of the user's own is in scope \"user\"."
	case in.Usage == credential.UsageOAuth || in.Op == "oauth_connect_start" || in.Op == "oauth_disconnect":
		return "An OAuth connection of the user's own is made outside a run, with scope \"user\"."
	}
	return "A crypto key of the user's own is made outside a run, with scope \"user\"; a key for the agent, by its holder or an operator."
}

// placedForAgent is the refusal of a member's run that would replace or delete
// a credential an operator placed for its agent.
func placedForAgent(op, name string) tools.Result {
	return errPermission(fmt.Sprintf("%s: %q was placed for this agent by an operator, and a member's run does not replace or delete it", op, name),
		"Choose another name, or ask the operator who placed it. For a value of the user's own, pass scope \"user\".")
}
