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
	if scope != "tenant" || !credentialOpWrites(in.Op) {
		return tools.Result{}, false
	}
	if c.managesTenantCredential(ctx, in.Name) {
		return tools.Result{}, false
	}
	hint := "Pass scope \"user\" for a credential of your own, or ask an operator to store it for the tenant."
	if namesNoCaller(ctx) {
		hint = "Nothing records who started this run, so it does not count as an operator's. Ask an operator to store the credential outside a run."
	}
	return errPermission(fmt.Sprintf("%s: a tenant credential is managed by a tenant operator", in.Op), hint), true
}

// credentialOpWrites reports whether op changes a credential.
func credentialOpWrites(op string) bool {
	return op != "" && op != "list" && credentialACLVerb(op) == "manage"
}

// namesNoCaller reports a run that records nobody who started it: no compiled
// set and no principal.
func namesNoCaller(ctx context.Context) bool {
	_, ok := auth.PrincipalFromContext(ctx)
	return callInRun(ctx) && !ok && tools.CallerACL(ctx) == nil
}

// managesTenantCredential reports whether the caller may change the tenant
// credential name: an operator, or one a rule allows.
func (c *CredentialDef) managesTenantCredential(ctx context.Context, name string) bool {
	if callerIsOperator(ctx, c.AuthConfigured) {
		return true
	}
	eff := tools.CallerACL(ctx)
	return eff != nil && actsInTenant(eff, tools.RunIdentity(ctx).TenantID) &&
		authz.Grants(ctx, eff, "manage", credentialACLResource("tenant", "", name))
}

// callerIsOperator reports whether the caller is an operator of the tenant it
// acts in. In a run the caller is whoever started its tree (or the owner of
// the trigger that did), so an operator's run is one and a member's is not.
//
// A run needs evidence of that operator: its set, or the principal that
// started it. With neither (a run resumed from a record that names no caller,
// a schedule with no recorded owner) it is no operator's while auth is
// configured. TierForPrincipal cannot be asked about it: it reads no principal
// as open mode, which is right off a run, where the transport has turned an
// unauthenticated call away, and wrong in one. A nil authConfigured reads as
// configured.
func callerIsOperator(ctx context.Context, authConfigured func(context.Context) bool) bool {
	if tools.IsOperatorPlane(ctx) || operatorStarted(ctx) {
		return true
	}
	if _, ok := auth.PrincipalFromContext(ctx); ok || tools.CallerACL(ctx) != nil || tools.AuthorIsolated(ctx) {
		return false
	}
	return authConfigured != nil && !authConfigured(ctx)
}

// operatorStarted reports whether the caller a run records is an operator of
// the tenant it acts in. False when it records nobody.
func operatorStarted(ctx context.Context) bool {
	if eff := tools.CallerACL(ctx); eff != nil {
		return actsInTenant(eff, tools.RunIdentity(ctx).TenantID) && isOperatorSet(eff)
	}
	if tools.AuthorIsolated(ctx) {
		return false
	}
	// No compiled set: the starter's class decides, so a store that could not
	// be read never opens the scope to a member.
	p, ok := auth.PrincipalFromContext(ctx)
	return ok && tools.TierForPrincipal(p, true, tools.RunIdentity(ctx).TenantID) == tools.TierOperatorPlane
}

// isOperatorSet reports whether eff is an operator's, and is held to no one
// who is not one (a webhook's run that acts as a user is held to both).
func isOperatorSet(eff *authz.Effective) bool {
	if !aclres.IsOperatorClass(eff.Subject.Class) {
		return false
	}
	for _, h := range eff.HeldTo() {
		if !isOperatorRef(h) {
			return false
		}
	}
	return true
}

func isOperatorRef(r authz.SubjectRef) bool { return aclres.IsOperatorClass(r.Class) }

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
