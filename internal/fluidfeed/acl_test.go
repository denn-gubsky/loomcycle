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
