package config

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// RFC HR §3.5, D16: workspace.feed_tools reaches the agent from yaml and
// JSON, and names each MCP tool exactly: no wildcard, no repeat, a bound.
func TestAgentWorkspace_FeedToolsAreReadAndChecked(t *testing.T) {
	cfg, err := loadYAMLString(t, workspaceYAMLHead+"    workspace:\n      open: true\n      feed_tools: [mcp__flights__status]\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Agents["coder"].Workspace; !reflect.DeepEqual(got, &AgentWorkspace{Open: true, FeedTools: []string{"mcp__flights__status"}}) {
		t.Errorf("yaml: Workspace = %+v", got)
	}
	var w AgentWorkspace
	if err := json.Unmarshal([]byte(`{"open":true,"feed_tools":["mcp__a__b"]}`), &w); err != nil || !reflect.DeepEqual(w.FeedTools, []string{"mcp__a__b"}) {
		t.Fatalf("json: %+v, %v", w, err)
	}

	many := make([]string, MaxFeedTools+1)
	for i := range many {
		many[i] = fmt.Sprintf("mcp__s__t%d", i)
	}
	for _, tc := range []struct {
		list []string
		want string
	}{
		{[]string{"mcp__flights__*"}, `workspace.feed_tools[0]: "mcp__flights__*" is not one MCP tool`},
		{[]string{"mcp__*"}, `workspace.feed_tools[0]`},
		{[]string{"Read"}, `workspace.feed_tools[0]: "Read"`},
		{[]string{"mcp__flights"}, `workspace.feed_tools[0]`},
		{[]string{"mcp____status"}, `workspace.feed_tools[0]`},
		{[]string{"mcp__flights__"}, `workspace.feed_tools[0]`},
		{[]string{"mcp__flights__a b"}, `workspace.feed_tools[0]`},
		{[]string{"mcp__a__b", "mcp__a__b"}, `workspace.feed_tools[1]: "mcp__a__b" is listed twice`},
		{many, fmt.Sprintf("workspace.feed_tools: at most %d", MaxFeedTools)},
	} {
		err := ValidateAgentWorkspace(&AgentWorkspace{Open: true, FeedTools: tc.list})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q", tc.list, err, tc.want)
		}
	}
	if err := ValidateAgentWorkspace(&AgentWorkspace{Open: true, FeedTools: []string{"mcp__flights__status", "mcp__my_srv__get_rows"}}); err != nil {
		t.Errorf("well-formed names refused: %v", err)
	}
}

func TestAgentWorkspace_CloneCopiesFeedTools(t *testing.T) {
	w := &AgentWorkspace{Open: true, FeedTools: []string{"mcp__a__b"}}
	c := w.Clone()
	c.FeedTools[0] = "mcp__x__y"
	if w.FeedTools[0] != "mcp__a__b" {
		t.Error("Clone aliased the feed tools list")
	}
}
