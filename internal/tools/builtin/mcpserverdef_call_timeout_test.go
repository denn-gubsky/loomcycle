package builtin

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// call_timeout_seconds set at create reaches the stored body, the registry a
// call reads, a fresh boot's registry and a fork that does not restate it; it
// is content, and one out of range is refused.
func TestMCPServerDefTool_CallTimeoutRoundTrips(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	createDefFor(t, tool, ctx, "slow", `{`+brURL+`}`)
	res := execDef(t, tool, ctx, `{"op":"fork","name":"slow","promote":true,"discover":false,"overlay":{"call_timeout_seconds":900}}`)
	if res.IsError || decodeResult(t, res.Text)["deduplicated"] == true {
		t.Fatalf("fork: %s", res.Text)
	}
	if res := execDef(t, tool, ctx, `{"op":"fork","name":"slow","promote":true,"discover":false,"overlay":{"description":"moved"}}`); res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	if got := storedOverlay(t, tool, "", "slow").CallTimeoutSeconds; got != 900 {
		t.Errorf("stored = %d", got)
	}
	reg := loommcp.NewDynamicRegistry()
	if _, err := RehydrateMCPRegistry(context.Background(), tool.Store, tool.Cfg.MCPServers, reg, slog.New(slog.NewTextHandler(t.Output(), nil))); err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]*loommcp.DynamicRegistry{"live": tool.Registry, "rehydrated": reg} {
		if spec, ok := r.Get("", "slow"); !ok || spec.CallTimeoutSeconds != 900 {
			t.Errorf("%s registry = %+v, %v", name, spec, ok)
		}
	}
	for _, v := range []string{"-1", "3601"} {
		res := execDef(t, tool, ctx, `{"op":"create","name":"bad","discover":false,"overlay":{`+brURL+`,"call_timeout_seconds":`+v+`}}`)
		if !res.IsError || !strings.Contains(res.Text, "call_timeout_seconds") {
			t.Errorf("%s: %s", v, res.Text)
		}
	}
}
