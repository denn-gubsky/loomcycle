package grpc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// literalDefConnector runs the two real tools whose definitions hold headers.
type literalDefConnector struct {
	realToolConnector
	mcpTool  *builtin.MCPServerDef
	hookTool *builtin.HookDef
}

func (c *literalDefConnector) MCPServerDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	res, err := c.mcpTool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError}, err
}

func (c *literalDefConnector) HookDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	res, err := c.hookTool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError}, err
}

// The gRPC RPCs answer a literal header to nobody, as the HTTP routes do.
func TestLiteralDef_NobodyReadsALiteralHeaderOverGRPC(t *testing.T) {
	const literal = "dummy-literal-value-1"
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{}
	cfg.Env.HTTPHostAllowlist = []string{"peer.example"}
	s := New(Config{Store: st, Connector: &literalDefConnector{
		mcpTool:  &builtin.MCPServerDef{Store: st, Cfg: cfg, Registry: loommcp.NewDynamicRegistry()},
		hookTool: &builtin.HookDef{Store: st, Cfg: cfg},
	}})
	for _, f := range []struct {
		name, overlay string
		rpc           func(context.Context, *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error)
	}{
		{"MCPServerDef", `{"transport":"http","url":"https://peer.example/mcp","headers":{"Authorization":"Bearer ` + literal + `"}}`, s.MCPServerDef},
		{"HookDef", `{"event":"pre","body":{"kind":"http","url":"https://peer.example/hook","headers":{"Authorization":"Bearer ` + literal + `"}}}`, s.HookDef},
	} {
		t.Run(f.name, func(t *testing.T) {
			call := func(ctx context.Context, input string) {
				t.Helper()
				resp, err := f.rpc(ctx, &loomcyclepb.SubstrateRequest{InputJson: []byte(input)})
				if err != nil {
					t.Fatal(err)
				}
				raw := string(resp.GetOutputJson())
				if resp.GetIsError() {
					t.Fatalf("%s: %s", input, raw)
				}
				if strings.Contains(raw, literal) || !strings.Contains(raw, "literal value hidden by loomcycle") {
					t.Errorf("the answer to %s: %s", input, raw)
				}
			}
			call(as(operatorP), `{"op":"create","name":"peer","overlay":`+f.overlay+`}`)
			call(as(operatorP), `{"op":"list","name":"peer"}`)
			call(as(memberP), `{"op":"list","name":"peer"}`)
		})
	}
}
