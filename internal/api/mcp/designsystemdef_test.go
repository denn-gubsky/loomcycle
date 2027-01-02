package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// RFC HM Amendment 4 §A4.9: over MCP a tenant operator's designsystemdef
// call runs as its own tenant (mcpPrincipalCtx), and the tool is the tenant
// operator's: a member token is not offered it.
func TestDesignSystemDefTool_ConfinedToTheCallersTenantAndOperators(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tool := &builtin.DesignSystemDef{Store: st}
	operator := func(tenant string) context.Context {
		return mcpPrincipalCtx(auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
			auth.Principal{TenantID: tenant, Subject: "op-" + tenant, Scopes: []string{auth.ScopeTenant}}))
	}
	raw, _ := fluid.BuiltinDesign("mono")
	var design map[string]any
	_ = json.Unmarshal(raw, &design)
	delete(design, "name")
	in, _ := json.Marshal(map[string]any{"op": "create", "name": "brand", "design": design})
	res, err := tool.Execute(operator("acme"), in)
	if err != nil || res.IsError {
		t.Fatalf("acme create: %v %s", err, res.Text)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(res.Text), &out)
	get, _ := json.Marshal(map[string]any{"op": "get", "def_id": out["def_id"]})
	if res, _ := tool.Execute(operator("beta"), get); !res.IsError || !strings.Contains(res.Text, "not found") {
		t.Errorf("beta read acme's design: %s", res.Text)
	}
	if res, _ := tool.Execute(operator("acme"), get); res.IsError {
		t.Errorf("acme reads its own design: %s", res.Text)
	}

	if s, ok := toolScope("designsystemdef"); !ok || s != auth.ScopeTenant {
		t.Errorf("designsystemdef needs %q by name, want %q", s, auth.ScopeTenant)
	}
	if !tenantConfinableTools["designsystemdef"] {
		t.Error("designsystemdef is not tenant-confinable")
	}
}
