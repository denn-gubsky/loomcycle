package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// walk_group hands its arguments to the connector, list being the default, and
// says in a structured refusal what to do next.
func TestWalkGroupTool_DelegatesToTheConnector(t *testing.T) {
	mc := &mockConnector{walkGroupRes: connector.WalkGroupResult{Groups: []connector.WalkGroup{{Tenant: "acme", Name: "dev", MaxRunning: 3, Running: 2, Queued: 1}}}}
	env := &handlerEnv{connector: mc}
	res, err := handleWalkGroup(context.Background(), env, nil)
	if err != nil || res.IsError || mc.walkGroupReq.Op != "list" {
		t.Fatalf("default op: %v %+v, connector got %+v", err, res, mc.walkGroupReq)
	}
	if text := res.Content[0].Text; !strings.Contains(text, `"running":2`) || !strings.Contains(text, `"queued":1`) {
		t.Errorf("result = %s", text)
	}
	if _, err := handleWalkGroup(context.Background(), env, []byte(`{"op":"set","name":"dev","max_running":5,"tenant":"globex"}`)); err != nil {
		t.Fatal(err)
	}
	if want := (connector.WalkGroupRequest{Op: "set", Tenant: "globex", Name: "dev", MaxRunning: 5}); mc.walkGroupReq != want {
		t.Errorf("set: connector got %+v, want %+v", mc.walkGroupReq, want)
	}
	mc.walkGroupErr = connector.WithMessage(connector.ErrWalkGroupInUse, "walks of this group are running or waiting")
	res, _ = handleWalkGroup(context.Background(), env, []byte(`{"op":"delete","name":"dev"}`))
	if !res.IsError || !strings.Contains(string(res.StructuredContent), "business") {
		t.Errorf("a group in use: %+v", res)
	}
}

// A member's session lists the groups and cannot write one; a tenant operator
// can; an isolated user reaches neither.
func TestWalkGroupTool_MembersListAndOperatorsWrite(t *testing.T) {
	as := func(scopes ...string) context.Context {
		return auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "s", Scopes: scopes})
	}
	for who, tc := range map[string]struct {
		ctx         context.Context
		list, write bool
	}{
		"member":   {as(auth.ScopeRunsCreate, auth.ScopeRunsRead), true, false},
		"operator": {as(auth.ScopeTenant), true, true},
		"admin":    {as(auth.ScopeAdmin), true, true},
		"isolated": {as(auth.ScopeUser), false, false},
	} {
		for args, want := range map[string]bool{
			`{}`:            tc.list,
			`{"op":"list"}`: tc.list,
			`{"op":"set","name":"dev","max_running":9}`: tc.write,
			`{"op":"delete","name":"dev"}`:              tc.write,
			`{"op":"list","op":"set","name":"dev"}`:     false,
		} {
			mc := &mockConnector{}
			srv := New(Config{Connector: mc, Logger: discardLogger()})
			resps, _ := driveServerCtx(t, srv, tc.ctx, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"walk_group","arguments":`+args+`}}`+"\n")
			if len(resps) != 1 {
				t.Fatalf("%s %s: %d responses", who, args, len(resps))
			}
			if got := mc.walkGroupReq.Op != ""; got != want {
				t.Errorf("%s %s reached the connector = %v, want %v", who, args, got, want)
			}
		}
	}
}
