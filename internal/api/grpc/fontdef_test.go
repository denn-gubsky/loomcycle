package grpc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// fontToolConnector routes the FontDef RPC into the real tool.
type fontToolConnector struct {
	mockConnector
	tool *builtin.FontDef
}

func (c *fontToolConnector) FontDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	res, err := c.tool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError}, err
}

// RFC HM Amendment 5 §A5.1: the FontDef RPC stamps the caller's tenant from
// its principal, so a tenant operator uploads its own fonts and never reads
// another tenant's, by def_id or by face hash.
func TestGrpcFontDef_ConfinesEachTenantOperatorToItsOwnFonts(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	adapter := New(Config{Store: st, CancelReg: cancel.NewRegistry(), Connector: &fontToolConnector{tool: &builtin.FontDef{Store: st}}})
	operator := func(tenant string) context.Context {
		ctx := authz.WithMode(context.Background(), authz.ModeCompat)
		return auth.WithPrincipal(ctx, auth.Principal{TenantID: tenant, Subject: "op-" + tenant, Scopes: []string{auth.ScopeTenant}})
	}
	call := func(ctx context.Context, in map[string]any) (map[string]any, string, bool) {
		t.Helper()
		b, _ := json.Marshal(in)
		resp, err := adapter.FontDef(ctx, &loomcyclepb.SubstrateRequest{InputJson: b})
		if err != nil {
			t.Fatalf("FontDef: %v", err)
		}
		var out map[string]any
		_ = json.Unmarshal(resp.GetOutputJson(), &out)
		return out, string(resp.GetOutputJson()), resp.GetIsError()
	}
	var face string
	for _, n := range shell.FontNames() {
		if strings.HasPrefix(n, "jetbrainsmono.") {
			b, _, _ := shell.Font(n)
			face = base64.StdEncoding.EncodeToString(b)
		}
	}
	out, text, isErr := call(operator("acme"), map[string]any{"op": "create", "name": "acme-mono", "family": "Acme Mono", "license": "OFL-1.1",
		"faces": []map[string]any{{"weight": 400, "style": "normal", "data": face}}})
	if isErr || out["version"] != float64(1) {
		t.Fatalf("acme create: %.300s", text)
	}
	sha := out["definition"].(map[string]any)["faces"].([]any)[0].(map[string]any)["sha256"]
	for _, in := range []map[string]any{{"op": "get", "def_id": out["def_id"]}, {"op": "face", "sha256": sha}} {
		if _, text, isErr := call(operator("beta"), in); !isErr || !strings.Contains(text, "not found") {
			t.Errorf("beta %v: %s", in["op"], text)
		}
	}
	if _, text, isErr := call(operator("acme"), map[string]any{"op": "face", "sha256": sha}); isErr {
		t.Errorf("acme reads its own face: %.200s", text)
	}
}
