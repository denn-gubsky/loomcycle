package grpc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// designToolConnector routes the DesignSystemDef RPC into the real tool.
type designToolConnector struct {
	mockConnector
	tool *builtin.DesignSystemDef
}

func (c *designToolConnector) DesignSystemDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	res, err := c.tool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError}, err
}

// RFC HM Amendment 4 §A4.9: the DesignSystemDef RPC stamps the caller's
// tenant from its principal, so a tenant operator writes its own designs and
// never reads another tenant's, even by def_id.
func TestGrpcDesignSystemDef_ConfinesEachTenantOperatorToItsOwnDesigns(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	adapter := New(Config{Store: st, CancelReg: cancel.NewRegistry(), Connector: &designToolConnector{tool: &builtin.DesignSystemDef{Store: st}}})
	operator := func(tenant string) context.Context {
		ctx := authz.WithMode(context.Background(), authz.ModeCompat)
		return auth.WithPrincipal(ctx, auth.Principal{TenantID: tenant, Subject: "op-" + tenant, Scopes: []string{auth.ScopeTenant}})
	}
	call := func(ctx context.Context, in map[string]any) (map[string]any, string, bool) {
		t.Helper()
		b, _ := json.Marshal(in)
		resp, err := adapter.DesignSystemDef(ctx, &loomcyclepb.SubstrateRequest{InputJson: b})
		if err != nil {
			t.Fatalf("DesignSystemDef: %v", err)
		}
		var out map[string]any
		_ = json.Unmarshal(resp.GetOutputJson(), &out)
		return out, string(resp.GetOutputJson()), resp.GetIsError()
	}
	raw, _ := fluid.BuiltinDesign("bloom")
	var design map[string]any
	_ = json.Unmarshal(raw, &design)
	delete(design, "name")

	out, text, isErr := call(operator("acme"), map[string]any{"op": "create", "name": "brand", "design": design})
	if isErr || out["version"] != float64(1) {
		t.Fatalf("acme create: %s", text)
	}
	id := out["def_id"]
	if _, text, isErr := call(operator("beta"), map[string]any{"op": "get", "def_id": id}); !isErr || !strings.Contains(text, "not found") {
		t.Errorf("beta read acme's design: %s", text)
	}
	if out, text, _ := call(operator("beta"), map[string]any{"op": "list"}); len(out["names"].([]any)) != 0 {
		t.Errorf("beta lists acme's designs: %s", text)
	}
	if _, text, isErr := call(operator("acme"), map[string]any{"op": "get", "def_id": id}); isErr {
		t.Errorf("acme reads its own design: %s", text)
	}
}
