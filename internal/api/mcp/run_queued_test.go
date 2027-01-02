package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// queuedRunConnector refuses steering as the server does for a queued run.
type queuedRunConnector struct{ mockConnector }

func (*queuedRunConnector) RetuneRun(context.Context, string, connector.RunOverrides) error {
	return connector.ErrRunQueued
}

func (*queuedRunConnector) CompactRun(context.Context, string) (connector.CompactResult, error) {
	return connector.CompactResult{}, connector.ErrRunQueued
}

// A caller over MCP can tell a run that has not started, which is worth
// another try, from one that is gone.
func TestSteeringTools_ARunThatHasNotStartedIsARetryableRunQueued(t *testing.T) {
	env := &handlerEnv{connector: &queuedRunConnector{mockConnector{getRunResult: connector.Run{AgentID: "a_x", RunID: "r_x", Status: "queued"}}}}
	for name, tc := range map[string]struct {
		handle func(context.Context, *handlerEnv, json.RawMessage) (*loommcp.CallToolResult, error)
		args   string
	}{
		"retune_run":  {handleRetuneRun, `{"agent_id":"a_x","max_iterations":5}`},
		"compact_run": {handleCompactRun, `{"agent_id":"a_x"}`},
	} {
		res, err := tc.handle(context.Background(), env, json.RawMessage(tc.args))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got loommcp.StructuredError
		_ = json.Unmarshal(res.StructuredContent, &got)
		if !res.IsError || got.Code != connector.RunQueuedCode || !got.IsRetryable || !strings.Contains(res.Content[0].Text, "has not started") {
			t.Errorf("%s = %+v, structured %s; want a retryable run_queued error", name, res, res.StructuredContent)
		}
	}
}
