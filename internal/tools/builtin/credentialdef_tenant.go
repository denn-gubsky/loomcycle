package builtin

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// refuseTenantWrite holds every op that changes a tenant-scope credential to
// an operator, in every access-control mode. The value is what every run in
// the tenant sends, and what a webhook's deliveries are checked against, so a
// new name matters as much as a stored one: a tenant credential named after a
// provider's key stands in for the operator's key.
//
// The member baseline grants `use` there and never `manage`, but compat and
// shadow leave a question no rule answers to the route's gate, which admits a
// member (it manages its own credentials there). So the baseline's answer is
// asked here whatever the mode, as DefineDeniedScopesByACL does for a tenant's
// tables. A rule of the operator's that allows a member `manage` on the name
// is honoured in every mode too.
func (c *CredentialDef) refuseTenantWrite(ctx context.Context, in credentialDefInput, scope string) (tools.Result, bool) {
	if scope != "tenant" || in.Op == "" || in.Op == "list" || credentialACLVerb(in.Op) != "manage" {
		return tools.Result{}, false
	}
	if managesTenantCredential(ctx, in.Name) {
		return tools.Result{}, false
	}
	return errPermission(fmt.Sprintf("%s: a tenant credential is managed by a tenant operator", in.Op),
		"Pass scope \"user\" for a credential of your own, or ask an operator to store it for the tenant."), true
}

// managesTenantCredential reports whether the caller may change the tenant
// credential name. In a run the caller is whoever started its tree (or the
// owner of the trigger that did), so an operator's run may and a member's may
// not. A caller with no principal and no rules is open mode, the stdio MCP or
// an operator-declared trigger.
func managesTenantCredential(ctx context.Context, name string) bool {
	if tools.IsOperatorPlane(ctx) {
		return true
	}
	if eff := tools.CallerACL(ctx); eff != nil {
		return isOperatorSet(eff) || authz.Grants(ctx, eff, "manage", credentialACLResource("tenant", "", name))
	}
	// No compiled set: its class decides, so a store that could not be read
	// never opens the scope to a member.
	p, ok := auth.PrincipalFromContext(ctx)
	return !tools.AuthorIsolated(ctx) &&
		tools.TierForPrincipal(p, ok, tools.RunIdentity(ctx).TenantID) == tools.TierOperatorPlane
}

// isOperatorSet reports whether eff is an operator's, and is held to no one
// who is not one (a webhook's run that acts as a user is held to both).
func isOperatorSet(eff *authz.Effective) bool {
	if !aclres.IsOperatorClass(eff.Subject.Class) {
		return false
	}
	for _, h := range eff.HeldTo() {
		if !aclres.IsOperatorClass(h.Class) {
			return false
		}
	}
	return true
}
