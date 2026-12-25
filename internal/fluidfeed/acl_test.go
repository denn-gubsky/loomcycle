package fluidfeed

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
)

// RFC HR §3.5: an mcp feed's caller's access-control rules are read again
// before each call, so a deny bound after the feed was declared stops it.

func rulesFor(t *testing.T, rules ...authz.Rule) *authz.Effective {
	t.Helper()
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "t", ID: "alice"},
		Bindings: []authz.Binding{{ACL: "a", SubjectKind: authz.SubjectTenant}},
		ACLs:     map[string]authz.ACLVersion{"a": {ACL: authz.ACL{Name: "a", Rules: rules}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return eff
}

func mcpStored(acl *fluid.FeedACLSubject) fluid.StoredFeed {
	return fluid.StoredFeed{
		Feed:   fluid.Feed{MCP: &fluid.FeedMCP{Server: "flights", Tool: "status"}},
		Source: fluid.FeedSource{Tool: "mcp__flights__status", Agent: "dash", ACL: acl},
	}
}

func TestMayCall_ReadsTheCallersRulesAgainForEachCall(t *testing.T) {
	alice := &fluid.FeedACLSubject{TenantID: "t", ID: "alice", Groups: []string{"ops"}}
	allow := rulesFor(t, authz.Rule{Effect: authz.Allow, Actions: []string{"invoke"}, Resources: []string{"mcp:flights/status"}})
	deny := rulesFor(t, authz.Rule{Effect: authz.Deny, Actions: []string{"invoke"}, Resources: []string{"mcp:flights/status"}})

	current := allow
	var asked []authz.Subject
	resolve := func(_ context.Context, s authz.Subject) (*authz.Effective, error) {
		asked = append(asked, s)
		return current, nil
	}
	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeEnforce} {
		current = allow
		if err := MayCall(context.Background(), resolve, mode, mcpStored(alice)); err != nil {
			t.Fatalf("%s: allowed tool refused: %v", mode, err)
		}
		// A deny bound since the feed was declared stops the next call.
		current = deny
		err := MayCall(context.Background(), resolve, mode, mcpStored(alice))
		if err == nil || !strings.Contains(err.Error(), "no longer let it call mcp__flights__status") {
			t.Fatalf("%s: denied tool: err = %v", mode, err)
		}
	}
	if len(asked) == 0 || asked[0].ID != "alice" || asked[0].TenantID != "t" || len(asked[0].Groups) != 1 {
		t.Fatalf("rules read for %+v, want the declaring caller", asked)
	}
}

func TestMayCall_FailsClosedWhenTheRulesCannotBeRead(t *testing.T) {
	alice := &fluid.FeedACLSubject{TenantID: "t", ID: "alice"}
	failing := func(context.Context, authz.Subject) (*authz.Effective, error) {
		return nil, errors.New("store down: postgres://secret@db")
	}
	err := MayCall(context.Background(), failing, authz.ModeCompat, mcpStored(alice))
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err = %v", err)
	}
	if err := MayCall(context.Background(), nil, authz.ModeCompat, mcpStored(alice)); err == nil {
		t.Fatal("a feed with a caller was called with no resolver to read its rules")
	}
}

func TestMayCall_AFeedOfARunHeldToNoRules(t *testing.T) {
	if err := MayCall(context.Background(), nil, authz.ModeCompat, mcpStored(nil)); err != nil {
		t.Fatalf("compat: %v", err)
	}
	if err := MayCall(context.Background(), nil, authz.ModeEnforce, mcpStored(nil)); err == nil {
		t.Fatal("enforce: a feed with no caller's rules was called")
	}
}

// A rule's conditions read the declaring run: the agent of any feed, and the
// transport, address and depth of one stored with them.
func TestAuthority_JudgesAsTheDeclaringRun(t *testing.T) {
	deny := func(when authz.Condition) *authz.Effective {
		return rulesFor(t, authz.Rule{Effect: authz.Deny, Actions: []string{"invoke"}, Resources: []string{"mcp:flights/status"}, When: &when})
	}
	origin := &fluid.FeedOrigin{Transport: "http", SourceIP: "10.0.0.7", Depth: 1}
	for _, c := range []struct {
		name    string
		when    authz.Condition
		origin  *fluid.FeedOrigin
		refused bool
	}{
		{"its agent", authz.Condition{Agent: "dash"}, nil, true},
		{"another agent", authz.Condition{Agent: "other"}, origin, false},
		{"its transport", authz.Condition{Transport: []string{"http"}}, origin, true},
		{"another transport", authz.Condition{Transport: []string{"mcp"}}, origin, false},
		{"a transport nobody recorded", authz.Condition{Transport: []string{"mcp"}}, nil, true},
		{"its address", authz.Condition{SourceCIDR: []string{"10.0.0.0/8"}}, origin, true},
		{"another address", authz.Condition{SourceCIDR: []string{"192.168.0.0/16"}}, origin, false},
	} {
		eff := deny(c.when)
		f := mcpStored(&fluid.FeedACLSubject{TenantID: "t", ID: "alice"})
		f.Source.Origin = c.origin
		err := MayCall(context.Background(), func(context.Context, authz.Subject) (*authz.Effective, error) { return eff, nil }, authz.ModeCompat, f)
		if (err != nil) != c.refused {
			t.Errorf("a deny on %s: err = %v, want refused %v", c.name, err, c.refused)
		}
	}
}

// A feed declared by a run held to a webhook author's rules too is held to
// both, in the stricter of the two tenants' modes.
func TestMayCall_IsHeldToEverySubjectTheDeclaringRunWas(t *testing.T) {
	f := mcpStored(&fluid.FeedACLSubject{TenantID: "t", ID: "alice", HeldTo: []fluid.FeedACLSubject{{TenantID: "ops-tenant", ID: "ops", Class: "member"}}})
	allow := rulesFor(t, authz.Rule{Effect: authz.Allow, Actions: []string{"invoke"}, Resources: []string{"mcp:flights/status"}})
	author := allow
	resolve := func(_ context.Context, s authz.Subject) (*authz.Effective, error) {
		if s.TenantID == "ops-tenant" && s.ID == "ops" && s.Class == "member" {
			return author, nil
		}
		return allow, nil
	}
	if err := MayCall(context.Background(), resolve, authz.ModeCompat, f); err != nil {
		t.Fatalf("both allow it: %v", err)
	}
	author = rulesFor(t, authz.Rule{Effect: authz.Deny, Actions: []string{"invoke"}, Resources: []string{"mcp:flights/status"}})
	if err := MayCall(context.Background(), resolve, authz.ModeCompat, f); err == nil {
		t.Error("the author's deny did not stop the call")
	}
	modes := func(tenant string) authz.Mode {
		if tenant == "ops-tenant" {
			return authz.ModeEnforce
		}
		return authz.ModeCompat
	}
	if m := ModeOf(modes, "t", f); m != authz.ModeEnforce {
		t.Errorf("mode = %v, want the stricter tenant's", m)
	}
}
