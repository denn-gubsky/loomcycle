package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

func TestServer_ListWalkSteps_PassesThePageAndReturnsTheHTTPAnswer(t *testing.T) {
	call := func(mc *mockConnector, args string) loommcp.CallToolResult {
		t.Helper()
		resps, _ := driveServer(t, New(Config{Connector: mc, Logger: discardLogger()}),
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_walk_steps","arguments":`+args+`}}`+"\n")
		var res loommcp.CallToolResult
		if err := json.Unmarshal(resps[0].Result, &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	mc := &mockConnector{walkStepsResult: connector.WalkSteps{WalkID: "r_w", Recorded: "full", Steps: []connector.WalkStep{}, NextCursor: "step_9", ByWithheld: true}}
	res := call(mc, `{"walk_id":"r_w","limit":5,"cursor":"step_4"}`)
	if got, want := mc.walkStepsArgs.Load(), (listWalkCall{"r_w", 5, "step_4"}); got != want {
		t.Errorf("connector saw %+v, want %+v", got, want)
	}
	want, err := json.Marshal(mc.walkStepsResult)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if res.IsError || json.Unmarshal([]byte(res.Content[0].Text), &a) != nil || json.Unmarshal(want, &b) != nil || fmt.Sprint(a) != fmt.Sprint(b) {
		t.Errorf("result = %+v, want %s", res, want)
	}

	if res := call(&mockConnector{walkStepsErr: fmt.Errorf("%w: no", connector.ErrInvalidWalkSteps)}, `{"walk_id":"r_w","limit":500}`); !res.IsError || !strings.Contains(string(res.StructuredContent), "1 to 200") {
		t.Errorf("a bad limit = %+v, want a validation error saying what to send", res)
	}
	for _, err := range []error{&store.ErrNotFound{Kind: "run", ID: "r_w"}, connector.ErrAuditUnavailable} {
		if res := call(&mockConnector{walkStepsErr: err}, `{"walk_id":"r_w"}`); !res.IsError || !strings.Contains(res.Content[0].Text, err.Error()) {
			t.Errorf("%v = %+v, want a tool error", err, res)
		}
	}
}
