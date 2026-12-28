package builtin

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Who may write a tenant credential when no route gate stands before the
// tool: a run's caller by its compiled set (both sets, for a trigger's run
// that acts as a user), and by its token's class when no set was compiled.
func TestCredentialDef_TenantWriteFollowsWhoeverStartedTheRun(t *testing.T) {
	set := func(class, baseline string) *authz.Effective {
		t.Helper()
		eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "tnt", ID: class + "-1", Class: class},
			Bindings: []authz.Binding{{ACL: baseline, SubjectKind: authz.SubjectTenant}},
			ACLs:     map[string]authz.ACLVersion{baseline: {ACL: authz.Baselines()[baseline]}}, Now: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return eff
	}
	operator, member := set("tenant", authz.BaselineTenantOperator), set("member", authz.BaselineMember)
	underSet := func(eff *authz.Effective) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return tools.WithRunPolicy(ctx, tools.RunPolicy{ACL: eff})
		}
	}
	underToken := func(scopes ...string) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return auth.WithPrincipal(ctx, auth.Principal{TenantID: "tnt", Subject: "u1", Scopes: scopes})
		}
	}
	noCaller := func(ctx context.Context) context.Context { return ctx }
	open, configured := noAuthConfigured, func(context.Context) bool { return true }
	for name, tc := range map[string]struct {
		as   func(context.Context) context.Context
		auth func(context.Context) bool
		want bool
	}{
		"an operator's set":                        {underSet(operator), configured, true},
		"a member's set":                           {underSet(member), configured, false},
		"an operator's trigger acting as a member": {underSet(member.Within(operator)), configured, false},
		"a member's trigger acting as an operator": {underSet(operator.Within(member)), configured, false},
		"no set, a member's token":                 {underToken(auth.ScopeRunsCreate), configured, false},
		"no set, a tenant operator's token":        {underToken(auth.ScopeTenant), configured, true},
		"no caller, open mode":                     {noCaller, open, true},
		"no caller, auth configured":               {noCaller, configured, false},
		"no caller, nothing says whether auth is":  {noCaller, nil, false},
		"no caller but an operator plane's stamp": {func(ctx context.Context) context.Context {
			return tools.WithCallerTier(ctx, tools.TierOperatorPlane)
		}, configured, false},
	} {
		c, base := credFixture(t, "u1", testKEK())
		c.AuthConfigured = tc.auth
		ctx := tools.WithRunID(tc.as(base), "r_run")
		_, res := credExec(t, c, ctx, `{"op":"create","scope":"tenant","name":"S","value":"v"}`)
		if !res.IsError != tc.want {
			t.Errorf("%s: written=%v (%s), want %v", name, !res.IsError, res.Text, tc.want)
		}
		if !tc.want && !strings.Contains(res.Text, "managed by a tenant operator") {
			t.Errorf("%s: refusal = %s", name, res.Text)
		}
		if _, res := credExec(t, c, ctx, `{"op":"create","scope":"user","name":"mine","value":"v"}`); res.IsError {
			t.Errorf("%s: the caller's own credential refused: %s", name, res.Text)
		}
	}
}
