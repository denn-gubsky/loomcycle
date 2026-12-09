package builtin

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// G43: AgentDef create and fork store a workspace.egress grant naming a
// route that does not exist, and say so in their answer. Never a refusal:
// the route may be added later.
func TestAgentDefTool_CreateAndForkWarnWhenWorkspaceEgressNamesNoRoute(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctx = operatorPlane(ctx)
	m := lifecycle.New(nil, tool.Store, lifecycle.Limits{}, nil)
	m.SetEgress(nil, lifecycle.OperatorRoutes(map[string]config.EgressRoute{"pypi": {URL: "https://pypi.org/"}}))
	tool.Routes = m

	warnings := func(t *testing.T, input string) []string {
		t.Helper()
		res, err := tool.Execute(ctx, json.RawMessage(input))
		if err != nil || res.IsError {
			t.Fatalf("%s: %s, %v", input, res.Text, err)
		}
		var out struct {
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatal(err)
		}
		return out.Warnings
	}
	got := warnings(t, `{"op":"create","name":"demo","overlay":{"system_prompt":"p","tools":["Read"],"workspace":{"ops":["read"],"egress":["pypi","weather-api"]}}}`)
	if len(got) != 1 || !strings.Contains(got[0], `"weather-api"`) || !strings.Contains(got[0], `no route named "weather-api" exists`) {
		t.Errorf("create warnings = %q, want one naming weather-api", got)
	}
	got = warnings(t, `{"op":"fork","name":"demo","overlay":{"system_prompt":"q"}}`)
	if len(got) != 1 || !strings.Contains(got[0], `"weather-api"`) {
		t.Errorf("fork warnings = %q, want one naming weather-api", got)
	}
	if got := warnings(t, `{"op":"create","name":"demo2","overlay":{"system_prompt":"p","tools":["Read"],"workspace":{"ops":["read"],"egress":["pypi"]}}}`); len(got) != 0 {
		t.Errorf("a grant whose routes all exist warned %q", got)
	}
}
