package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// triggerConnector runs the two real trigger definition tools.
type triggerConnector struct {
	realToolConnector
	webhookTool *builtin.WebhookDef
}

func (c *triggerConnector) WebhookDef(ctx context.Context, in json.RawMessage) (connector.ToolResult, error) {
	res, err := c.webhookTool.Execute(ctx, in)
	return connector.ToolResult{Text: res.Text, IsError: res.IsError}, err
}

// The gRPC RPCs answer a stored webhook and schedule by the rules the HTTP
// routes hold (review finding B-2): a literal credential to nobody, and the
// body to no member who does not hold the name.
func TestTriggerDef_AMemberReadsNeitherLiteralsNorAnotherHoldersBodyOverGRPC(t *testing.T) {
	const (
		literal = "dummy-literal-value-1"
		private = "private-agent-name"
	)
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	conn := &triggerConnector{webhookTool: &builtin.WebhookDef{Store: st, Cfg: &config.Config{}}}
	conn.scheduleTool = &builtin.ScheduleDef{Store: st, Cfg: &config.Config{}}
	s := New(Config{Store: st, Connector: conn})

	creds := `"user_credentials":{"jobs":"` + literal + `"}`
	for _, f := range []struct {
		name, overlay string
		rpc           func(context.Context, *loomcyclepb.SubstrateRequest) (*loomcyclepb.SubstrateResponse, error)
	}{
		{"WebhookDef", `{"enabled":true,"delivery":"spawn","agent":"` + private + `","auth":{"signing_secret_env":"LOOMCYCLE_WH_SECRET"},` + creds + `}`, s.WebhookDef},
		{"ScheduleDef", `{"enabled":true,"agent":"` + private + `","schedule":"0 6 * * *",` + creds + `}`, s.ScheduleDef},
	} {
		t.Run(f.name, func(t *testing.T) {
			call := func(ctx context.Context, input string) string {
				t.Helper()
				resp, err := f.rpc(ctx, &loomcyclepb.SubstrateRequest{InputJson: []byte(input)})
				if err != nil {
					t.Fatal(err)
				}
				raw := string(resp.GetOutputJson())
				if resp.GetIsError() {
					t.Fatalf("%s: %s", input, raw)
				}
				if strings.Contains(raw, literal) {
					t.Errorf("the literal credential is in the answer to %s: %s", input, raw)
				}
				return raw
			}
			var row struct {
				DefID string `json:"def_id"`
			}
			made := call(as(operatorP), fmt.Sprintf(`{"op":"create","name":"nightly","overlay":%s}`, f.overlay))
			if err := json.Unmarshal([]byte(made), &row); err != nil || row.DefID == "" {
				t.Fatalf("create: %v %s", err, made)
			}
			for _, read := range []string{fmt.Sprintf(`{"op":"get","def_id":%q}`, row.DefID), `{"op":"list","name":"nightly"}`} {
				if raw := call(as(operatorP), read); !strings.Contains(raw, private) || !strings.Contains(raw, `"masked_credentials":["jobs"]`) {
					t.Errorf("the operator's %s: %s", read, raw)
				}
				if raw := call(as(memberP), read); strings.Contains(raw, private) || !strings.Contains(raw, `"redacted":true`) {
					t.Errorf("a member's %s: %s", read, raw)
				}
			}
		})
	}
}
