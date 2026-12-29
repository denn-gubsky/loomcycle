package tools

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A definition that starts runs later — a schedule, a webhook, a team walk —
// fires with no token on ctx, so it carries its author's operator-key and
// isolation bits and the fired run is stamped from them. These two helpers are
// the one answer to "how restricted is whoever is authoring through ctx".
//
// Two sources can say so, and the more restrictive one wins:
//
//   - the RUN's own bits (RunIdentity). They are fixed at run start, inherited
//     unchanged by every sub-run and restored from the row on resume — where no
//     principal is on ctx at all. They also outlive a looser principal: a draft
//     started by another user keeps its creator's bits, while ctx carries the
//     starter's token.
//   - the live principal, when one is present. Off-run (the substrate plane)
//     this is the only source, exactly as before.
//
// Reading only the principal failed open for every run that has none, so a
// restricted run could leave behind a definition that fired unrestricted. An OR
// never widens: each source can only add a restriction.
//
// Neither source → false. That is open mode (no auth configured, nothing to
// restrict) or a principal that holds the operator key / is not confined, so
// there is no restriction to capture.

// AuthorOperatorKeyRestricted reports whether the author on ctx must be denied
// the operator's provider key. gateOn is the deployment gate; it governs only
// the principal's side — a run's bit was already computed under the gate when
// the run started, and resume enforces it as recorded.
func AuthorOperatorKeyRestricted(ctx context.Context, gateOn bool) bool {
	p, ok := auth.PrincipalFromContext(ctx)
	return RunIdentity(ctx).OperatorKeyRestricted || auth.OperatorKeyRestricted(p, ok, gateOn)
}

// AuthorIsolated reports whether the author on ctx is an isolated member whose
// runs must stay confined to its own user and agent scope. It has no deployment
// gate, like auth.IsIsolated.
func AuthorIsolated(ctx context.Context) bool {
	return RunIdentity(ctx).Isolated || auth.IsIsolated(auth.PrincipalFromContext(ctx))
}

// AuthorACLOwner is whose access-control set (RFC EY) binds what the author on
// ctx leaves behind to start runs later — a schedule, a webhook — recorded on
// the definition so each fire is narrowed by that set as it stands then (RFC
// EZ §1.5). In a run it is the run's originating caller (RunPolicy.ACL, which
// a resumed or restarted run carries with no principal on ctx); off-run the
// live principal's. A principal whose set could not be compiled is still
// named, with its class: the fire compiles the set again and refuses the run
// while it cannot, rather than the definition firing unnarrowed for ever.
//
// A run held to other subjects' rules too (a webhook's act_as_user) records
// them beside its user (SubjectRef.HeldTo), so what it leaves behind is no
// freer than the run was.
//
// nil: no subject — open mode, or a run no set binds. The
// definition then fires as before, on its captured bits alone.
func AuthorACLOwner(ctx context.Context) *authz.SubjectRef {
	if acl := PolicyOf(ctx).ACL; acl != nil {
		return acl.Ref()
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		return aclres.RefOf(p)
	}
	return nil
}

// AuthorDefPromoter is who is making a definition's version active through
// ctx, as the active pointer records it (RFC HP §2): the subject
// AuthorACLOwner names, and its class.
//
// The class is the plane, not the token's scopes alone:
//
//   - in a run (or with no stamp: the guard reads that as a run too) it is
//     DefPromoterRun, whoever started the run and whether or not a subject
//     reaches it (RFC HP addendum 2026-12-10). A later run may promote over
//     such a version (a member's, only over its own subject's: amendment
//     2026-12-29) and over nothing else held, so an operator's own run
//     must not record its promote as the operator's: that would let the
//     operator's next run be refused over its own run's work, and — the
//     reverse that matters — make a run's version look operator-held.
//   - off-run with no subject at all (open mode) is DefPromoterNobody —
//     never the operator's. This cannot tell whether auth is configured, so
//     it does not guess authority from an absence; the guard reads nobody as
//     held.
//   - off-run otherwise it is the caller tier the transport stamped
//     (IsOperatorPlane): a substrate:tenant token acting on another tenant is
//     a member there.
//
// Always recorded: a promote never leaves the class empty, which would read
// back as "holder unknown".
func AuthorDefPromoter(ctx context.Context) store.DefPromoter {
	subject := AuthorACLOwner(ctx)
	class := store.DefPromoterMember
	switch {
	case !IsOffRunPlane(ctx):
		class = store.DefPromoterRun
	case subject == nil:
		class = store.DefPromoterNobody
	case IsOperatorPlane(ctx):
		class = store.DefPromoterOperator
	}
	return store.DefPromoter{Subject: subject, Class: class}
}

// SurfaceStarter is whom a run started for a parked surface by a member's
// event runs as (RFC IH §6.13.4, P4b), captured from the author on ctx: the
// run that makes a surface persistent or adopts it, or the owner's own
// credential over HTTP. Each bit is the author's, by the rule above; the
// user's own credentials are withheld when ctx's run had them withheld; the
// ACL owner is whose set narrows the run, compiled again at each start.
// gateOn is the deployment's operator-key gate.
func SurfaceStarter(ctx context.Context, gateOn bool) *store.WorkspaceSurfaceStarter {
	st := &store.WorkspaceSurfaceStarter{
		Isolated:              AuthorIsolated(ctx),
		OperatorKeyRestricted: AuthorOperatorKeyRestricted(ctx, gateOn),
		NoUserScope:           RunIdentity(ctx).NoUserScope(),
	}
	if ref := AuthorACLOwner(ctx); ref != nil {
		st.ACLTenantID, st.ACLSubject, st.ACLTokenDefID, st.ACLClass = ref.TenantID, ref.Subject, ref.TokenDefID, ref.Class
		st.ACLHeldTo = ref.HeldTo
	}
	return st
}
