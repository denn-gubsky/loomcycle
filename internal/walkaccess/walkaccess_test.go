package walkaccess

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func as(t *testing.T, tenant string, selectors ...string) context.Context {
	t.Helper()
	rules := make([]authz.Rule, 0, len(selectors))
	for _, sel := range selectors {
		rules = append(rules, authz.Rule{Effect: authz.Allow, Actions: []string{"read"}, Resources: []string{sel}})
	}
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: tenant, ID: "bob"}, Now: time.Now(),
		ACLs:     map[string]authz.ACLVersion{"l": {Version: 1, ACL: authz.ACL{Name: "l", Rules: rules}}},
		Bindings: []authz.Binding{{ACL: "l", SubjectKind: authz.SubjectTenant}}})
	if err != nil {
		t.Fatal(err)
	}
	return auth.WithPrincipal(context.Background(), auth.Principal{TenantID: tenant, Subject: "bob",
		Scopes: []string{auth.ScopeRunsRead}, Effective: eff})
}

// A rule reaches its own tenant's walks only. The shared tenant's name is
// empty, which the rules engine reads as the caller's own.
func TestOf_ARuleNeverReachesAnotherTenant(t *testing.T) {
	for _, tc := range []struct {
		caller, run string
		want        View
	}{{"acme", "acme", Row}, {"acme", "evil", Hidden}, {"acme", "", Hidden}, {"", "", Row}, {"", "acme", Hidden}} {
		run := store.Run{AgentID: "team:dev", TenantID: tc.run, UserID: "alice",
			ParentContext: &store.ParentContext{Labels: map[string]string{"project": "p"}}}
		if got := Of(as(t, tc.caller, "walk:*"), run); got != tc.want {
			t.Errorf("caller of %q, walk of %q: view %d, want %d", tc.caller, tc.run, got, tc.want)
		}
	}
}

func TestOf_APrincipalThatNamesNobodyIsGrantedNothing(t *testing.T) {
	ctx := as(t, "acme", "walk:*")
	p, _ := auth.PrincipalFromContext(ctx)
	p.Subject = ""
	run := store.Run{AgentID: "team:dev", TenantID: "acme", UserID: "alice",
		ParentContext: &store.ParentContext{Labels: map[string]string{"project": "p"}}}
	if got := Of(auth.WithPrincipal(ctx, p), run); got != Hidden {
		t.Errorf("view %d, want hidden", got)
	}
}

func TestWiden_AsksTheStoreForWhatTheRulesName(t *testing.T) {
	many := make([]string, 0, maxLabelMatches+1)
	for i := range maxLabelMatches + 1 {
		many = append(many, fmt.Sprintf("walk:project/p%d", i))
	}
	for name, tc := range map[string]struct {
		selectors []string
		want      []store.WalkLabelMatch
	}{
		"exact, once":     {[]string{"walk:project/a%2Fb", "walk:project/a%2Fb"}, []store.WalkLabelMatch{{Name: "project", Value: "a/b"}}},
		"a glob value":    {[]string{"walk:project/p*"}, []store.WalkLabelMatch{{Name: "project"}}},
		"every walk":      {[]string{"walk:*"}, []store.WalkLabelMatch{{}}},
		"more than asked": {many, []store.WalkLabelMatch{{}}},
		"no walk rule":    {[]string{"agent:*"}, nil},
	} {
		f := store.WalkFilter{TenantID: "acme", UserID: "bob"}
		if Widen(as(t, "acme", tc.selectors...), &f); !reflect.DeepEqual(f.OrLabels, tc.want) {
			t.Errorf("%s: %+v, want %+v", name, f.OrLabels, tc.want)
		}
	}
	f := store.WalkFilter{TenantID: "acme"}
	if Widen(as(t, "acme", "walk:*"), &f); f.OrLabels != nil {
		t.Errorf("a listing not narrowed to a user was given labels: %+v", f.OrLabels)
	}
}
