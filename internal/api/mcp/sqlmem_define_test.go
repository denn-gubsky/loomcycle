package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// RFC HN §3.3: over MCP a member's off-run grant held the tenant scope with
// `write`, and write covered CREATE/ALTER/DROP, so any member could drop a
// tenant table. The define verb takes that from a member; the tenant operator
// keeps it.
func TestMCPMemory_MemberCannotDropATenantTableOperatorCan(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	mem := &builtin.Memory{Store: st, SqlMem: mgr}

	operator := auth.Principal{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}}
	member := auth.Principal{TenantID: "acme", Subject: "mia", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}
	exec := func(p auth.Principal, scope, stmt string) (bool, map[string]any) {
		t.Helper()
		ctx := mcpPrincipalCtx(auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), p))
		in, _ := json.Marshal(map[string]any{"op": "sql_exec", "scope": scope, "statement": stmt})
		res, err := mem.Execute(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		var info map[string]any
		if res.Error != nil {
			info = map[string]any{"code": res.Error.Code, "category": string(res.Error.Category), "text": res.Text}
		}
		return !res.IsError, info
	}

	if ok, info := exec(operator, "tenant", "CREATE TABLE reg (id INTEGER)"); !ok {
		t.Fatalf("operator CREATE on tenant refused: %v", info)
	}
	if ok, info := exec(member, "tenant", "INSERT INTO reg VALUES (1)"); !ok {
		t.Fatalf("member INSERT on tenant refused: %v", info)
	}
	ok, info := exec(member, "tenant", "DROP TABLE reg")
	if ok {
		t.Fatal("a member dropped a tenant table over MCP")
	}
	if info["code"] != builtin.SQLCodeDefineDenied || info["category"] != "permission" || !strings.Contains(info["text"].(string), "define") {
		t.Fatalf("member DROP refusal = %v, want define_denied (permission)", info)
	}
	if ok, info := exec(member, "tenant", "CREATE TABLE mine (x INTEGER)"); ok || info["code"] != builtin.SQLCodeDefineDenied {
		t.Fatalf("member CREATE on tenant: ok=%v %v, want define_denied", ok, info)
	}
	// Its own scope is its own to shape.
	if ok, info := exec(member, "user", "CREATE TABLE mine (x INTEGER)"); !ok {
		t.Fatalf("member CREATE on its user scope refused: %v", info)
	}
	if ok, info := exec(operator, "tenant", "DROP TABLE reg"); !ok {
		t.Fatalf("operator DROP on tenant refused: %v", info)
	}
}
