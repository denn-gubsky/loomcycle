package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// RFC HM Amendment 5 §A5.1: over MCP a tenant operator's fontdef call runs as
// its own tenant (mcpPrincipalCtx), and the tool is the tenant operator's: a
// member token is not offered it (D25).
func TestFontDefTool_ConfinedToTheCallersTenantAndOperators(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tool := &builtin.FontDef{Store: st}
	operator := func(tenant string) context.Context {
		return mcpPrincipalCtx(auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
			auth.Principal{TenantID: tenant, Subject: "op-" + tenant, Scopes: []string{auth.ScopeTenant}}))
	}
	var face string
	for _, n := range shell.FontNames() {
		if strings.HasPrefix(n, "nunito.") {
			b, _, _ := shell.Font(n)
			face = base64.StdEncoding.EncodeToString(b)
		}
	}
	in, _ := json.Marshal(map[string]any{"op": "create", "name": "acme-round", "family": "Acme Round", "license": "OFL-1.1",
		"faces": []map[string]any{{"weight": 400, "style": "normal", "data": face}}})
	res, err := tool.Execute(operator("acme"), in)
	if err != nil || res.IsError {
		t.Fatalf("acme create: %v %.300s", err, res.Text)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(res.Text), &out)
	get, _ := json.Marshal(map[string]any{"op": "get", "def_id": out["def_id"]})
	if res, _ := tool.Execute(operator("beta"), get); !res.IsError || !strings.Contains(res.Text, "not found") {
		t.Errorf("beta read acme's font: %s", res.Text)
	}
	if res, _ := tool.Execute(operator("acme"), get); res.IsError {
		t.Errorf("acme reads its own font: %s", res.Text)
	}

	if s, ok := toolScope("fontdef"); !ok || s != auth.ScopeTenant {
		t.Errorf("fontdef needs %q by name, want %q", s, auth.ScopeTenant)
	}
	if !tenantConfinableTools["fontdef"] {
		t.Error("fontdef is not tenant-confinable")
	}
}
