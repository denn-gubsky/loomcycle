package tools

import (
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// baselineSet compiles a built-in class list bound tenant-wide, as the
// resolver does for a principal of that class.
func baselineSet(t *testing.T, baseline string, extra ...authz.Rule) *authz.Effective {
	t.Helper()
	acls := map[string]authz.ACLVersion{baseline: {ACL: authz.Baselines()[baseline]}}
	bindings := []authz.Binding{{ACL: baseline, SubjectKind: authz.SubjectTenant}}
	if len(extra) > 0 {
		acls["extra"] = authz.ACLVersion{ACL: authz.ACL{Name: "extra", Rules: extra}, Version: 1}
		bindings = append(bindings, authz.Binding{ACL: "extra", SubjectKind: authz.SubjectTenant})
	}
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "t", ID: "u"},
		Bindings: bindings, ACLs: acls, Now: time.Now(), Baseline: baseline})
	if err != nil {
		t.Fatal(err)
	}
	return eff
}

func TestDefineDeniedScopesByACL_RefusesTheTenantScopeToAMember(t *testing.T) {
	scopes := []string{"agent", "user", "tenant"}
	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeEnforce} {
		ctx := modeCtx(mode)
		if got := DefineDeniedScopesByACL(ctx, baselineSet(t, authz.BaselineMember), scopes, false); !reflect.DeepEqual(got, []string{"tenant"}) {
			t.Errorf("%s member = %v, want [tenant]", mode, got)
		}
		if got := DefineDeniedScopesByACL(ctx, baselineSet(t, authz.BaselineTenantOperator), scopes, true); got != nil {
			t.Errorf("%s tenant operator = %v, want none", mode, got)
		}
		if got := DefineDeniedScopesByACL(ctx, baselineSet(t, authz.BaselineIsolated), scopes, false); !reflect.DeepEqual(got, []string{"tenant"}) {
			t.Errorf("%s isolated = %v, want [tenant]", mode, got)
		}
		// A rule an operator binds lets a member define in the tenant scope.
		granted := baselineSet(t, authz.BaselineMember, authz.Rule{Effect: authz.Allow, Actions: []string{"define"}, Resources: []string{"sqlmem:tenant"}})
		if got := DefineDeniedScopesByACL(ctx, granted, scopes, false); got != nil {
			t.Errorf("%s member granted define = %v, want none", mode, got)
		}
		// A deny holds for the operator too.
		denied := baselineSet(t, authz.BaselineTenantOperator, authz.Rule{Effect: authz.Deny, Actions: []string{"define"}, Resources: []string{"sqlmem:user"}})
		if got := DefineDeniedScopesByACL(ctx, denied, scopes, true); !reflect.DeepEqual(got, []string{"user"}) {
			t.Errorf("%s operator with a define deny = %v, want [user]", mode, got)
		}
	}
	// No set (no resolver): the legacy answer, by who is calling.
	compat := modeCtx(authz.ModeCompat)
	if got := DefineDeniedScopesByACL(compat, nil, scopes, false); !reflect.DeepEqual(got, []string{"tenant"}) {
		t.Errorf("no set, not the operator = %v, want [tenant]", got)
	}
	if got := DefineDeniedScopesByACL(compat, nil, scopes, true); got != nil {
		t.Errorf("no set, the operator = %v, want none", got)
	}
	// Enforce with no set refuses everything (fail closed).
	if got := DefineDeniedScopesByACL(modeCtx(authz.ModeEnforce), nil, scopes, true); !reflect.DeepEqual(got, scopes) {
		t.Errorf("enforce with no set = %v, want every scope", got)
	}
}

func TestOffRunSqlMemPolicy_NarrowsByTheCallersRules(t *testing.T) {
	ctx := modeCtx(authz.ModeCompat)
	member := auth.Principal{TenantID: "t", Subject: "u", Scopes: []string{auth.ScopeRunsCreate},
		Effective: baselineSet(t, authz.BaselineMember, authz.Rule{Effect: authz.Deny, Actions: []string{"write"}, Resources: []string{"sqlmem:user"}})}
	got := OffRunSqlMemPolicy(ctx, member, true)
	if !reflect.DeepEqual(got.AllowedScopes, []string{"agent", "user", "tenant"}) ||
		!reflect.DeepEqual(got.ReadOnlyScopes, []string{"user"}) || !reflect.DeepEqual(got.DefineDeniedScopes, []string{"tenant"}) {
		t.Fatalf("member policy = %+v", got)
	}
	readDeny := auth.Principal{TenantID: "t", Subject: "u", Scopes: []string{auth.ScopeRunsCreate},
		Effective: baselineSet(t, authz.BaselineMember, authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"sqlmem:tenant"}})}
	if got := OffRunSqlMemPolicy(ctx, readDeny, true); !reflect.DeepEqual(got.AllowedScopes, []string{"agent", "user"}) {
		t.Fatalf("a read deny kept the scope: %+v", got)
	}
	if got := OffRunSqlMemPolicy(ctx, auth.Principal{}, false); len(got.AllowedScopes) != 3 || got.ReadOnlyScopes != nil || got.DefineDeniedScopes != nil {
		t.Fatalf("open mode = %+v, want every scope, unrestricted", got)
	}
}
