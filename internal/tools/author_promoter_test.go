package tools

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestAuthorDefPromoter_RecordsTheSubjectAndThePlane (RFC HP §2): a promote
// always records a class, so no path writes "holder unknown". Off-run the
// class is the stamped tier — a substrate:tenant token acting on another
// tenant is a member there — and in a run it is run, whoever started it (RFC
// HP addendum 2026-12-10), with the run's subject when one reaches it.
func TestAuthorDefPromoter_RecordsTheSubjectAndThePlane(t *testing.T) {
	member := auth.Principal{TenantID: "acme", Subject: "dev", Scopes: []string{auth.ScopeRunsCreate}}
	tenantOp := auth.Principal{TenantID: "acme", Subject: "ops", Scopes: []string{auth.ScopeTenant}}
	offRun := func(p auth.Principal, tier Tier) context.Context {
		return WithCallerTier(auth.WithPrincipal(context.Background(), p), tier)
	}
	inRun := func(ctx context.Context) context.Context {
		return WithRunID(WithRunIdentity(ctx, RunIdentityValue{TenantID: "acme", AgentID: "a1"}), "r1")
	}
	memberRunACL := UpdateRunPolicy(inRun(context.Background()), func(rp *RunPolicy) {
		rp.ACL = &authz.Effective{Subject: authz.Subject{TenantID: "acme", ID: "dev", Class: "member"}}
	})

	cases := []struct {
		name        string
		ctx         context.Context
		wantClass   string
		wantSubject string // "" = nobody
	}{
		// No subject is nobody's, whatever the tier says: open mode is the
		// operator plane, yet "no principal" is never recorded as operator.
		{"open mode off-run: no principal", WithCallerTier(context.Background(), TierOperatorPlane), store.DefPromoterNobody, ""},
		// No stamp is a run to the guard, so it records as one.
		{"no stamp, no principal", context.Background(), store.DefPromoterRun, ""},
		{"member off-run", offRun(member, TierMember), store.DefPromoterMember, "dev"},
		{"isolated member off-run", offRun(member, TierIsolated), store.DefPromoterMember, "dev"},
		{"tenant operator off-run in its own tenant", offRun(tenantOp, TierOperatorPlane), store.DefPromoterOperator, "ops"},
		{"tenant token stamped a member (another tenant)", offRun(tenantOp, TierMember), store.DefPromoterMember, "ops"},
		{"a run a member started", inRun(auth.WithPrincipal(context.Background(), member)), store.DefPromoterRun, "dev"},
		{"a resumed member run: its ACL, no principal", memberRunACL, store.DefPromoterRun, "dev"},
		{"a run a tenant operator started", inRun(auth.WithPrincipal(context.Background(), tenantOp)), store.DefPromoterRun, "ops"},
		// An auth-enabled run that carries no ACL subject and has no
		// principal on ctx (a fired schedule or webhook with no owner, a
		// resumed run): still a run, with no subject.
		{"a run with no ACL subject and no principal", inRun(context.Background()), store.DefPromoterRun, ""},
		{"a run whose policy has an ACL with no subject id", UpdateRunPolicy(inRun(context.Background()), func(rp *RunPolicy) {
			rp.ACL = &authz.Effective{Subject: authz.Subject{TenantID: "acme"}}
		}), store.DefPromoterRun, ""},
		// The operator tier stamped on an ancestor does not make a run the
		// operator's: the run id decides.
		{"a member run under an operator stamp", inRun(offRun(member, TierOperatorPlane)), store.DefPromoterRun, "dev"},
	}
	for _, c := range cases {
		got := AuthorDefPromoter(c.ctx)
		if got.Class != c.wantClass || !got.Recorded() {
			t.Errorf("%s: class %q (recorded=%v), want %q", c.name, got.Class, got.Recorded(), c.wantClass)
		}
		switch {
		case c.wantSubject == "" && got.Subject != nil:
			t.Errorf("%s: subject %+v, want nobody", c.name, *got.Subject)
		case c.wantSubject != "" && (got.Subject == nil || got.Subject.Subject != c.wantSubject):
			t.Errorf("%s: subject %+v, want %q", c.name, got.Subject, c.wantSubject)
		}
	}
}
