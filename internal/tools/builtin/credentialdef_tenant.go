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
	if c.managesTenantCredential(ctx, in.Name) {
		return tools.Result{}, false
	}
	hint := "Pass scope \"user\" for a credential of your own, or ask an operator to store it for the tenant."
	if callInRun(ctx) && tools.CallerACL(ctx) == nil {
		if _, ok := auth.PrincipalFromContext(ctx); !ok {
			hint = "Nothing records who started this run, so it does not count as an operator's. Ask an operator to store the credential outside a run."
		}
	}
	return errPermission(fmt.Sprintf("%s: a tenant credential is managed by a tenant operator", in.Op), hint), true
}

// managesTenantCredential reports whether the caller may change the tenant
// credential name. In a run the caller is whoever started its tree (or the
// owner of the trigger that did), so an operator's run may and a member's may
// not.
//
// A run needs evidence of that operator: its set, or the principal that
// started it. With neither (a run resumed from a record that names no caller,
// a schedule with no recorded owner) it is refused while auth is configured.
// TierForPrincipal cannot be asked about it: it reads no principal as open
// mode, which is right off a run, where the transport has turned an
// unauthenticated call away, and wrong in one.
func (c *CredentialDef) managesTenantCredential(ctx context.Context, name string) bool {
	if tools.IsOperatorPlane(ctx) {
		return true
	}
	if eff := tools.CallerACL(ctx); eff != nil {
		return actsInTenant(eff, tools.RunIdentity(ctx).TenantID) &&
			(isOperatorSet(eff) || authz.Grants(ctx, eff, "manage", credentialACLResource("tenant", "", name)))
	}
	if tools.AuthorIsolated(ctx) {
		return false
	}
	// No compiled set: the starter's class decides, so a store that could not
	// be read never opens the scope to a member.
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		return tools.TierForPrincipal(p, true, tools.RunIdentity(ctx).TenantID) == tools.TierOperatorPlane
	}
	return c.AuthConfigured != nil && !c.AuthConfigured(ctx)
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

// actsInTenant reports whether everyone eff answers for belongs to tenant,
// the one whose credential is written; an admin acts in any. No caller reaches
// a run of another tenant today: this holds if one ever does, as
// TierForPrincipal does for a caller with no compiled set.
func actsInTenant(eff *authz.Effective, tenant string) bool {
	if eff.Subject.Class != "admin" && eff.Subject.TenantID != tenant {
		return false
	}
	for _, h := range eff.HeldTo() {
		if h.Class != "admin" && h.TenantID != tenant {
			return false
		}
	}
	return true
}
