package builtin

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Which calls the loop may take a newer result of as replacing the earlier
// one (context.evict.duplicates_changed). A call that acts must never be one.
func TestCallReadsOnly_BuiltInsSayWhichCallsRead(t *testing.T) {
	for _, tc := range []struct {
		tool  tools.ReadOnlyCaller
		input string
		want  bool
	}{
		{&Document{}, `{"op":"get_chunk","id":"x"}`, true},
		{&Document{}, `{"op":"update_chunk","id":"x"}`, false},
		{&Document{}, `{"op":"classify"}`, false},
		{&Document{}, `{"op":"classify","write":"report"}`, true},
		{&Path{}, `{"op":"ls","path":"/"}`, true},
		{&Path{}, `{"op":"rm","path":"/a"}`, false},
		{&Memory{}, `{"op":"get","key":"k"}`, true},
		{&Memory{}, `{"op":"sql_query"}`, true},
		{&Memory{}, `{"op":"set","key":"k"}`, false},
		{&Memory{}, `{"op":"pending_drain"}`, false},
		{&Memory{}, `{"op":"sql_commit"}`, false},
		{&Memory{}, `{}`, false},
		{&Read{}, `{"path":"a"}`, true},
		{&Grep{}, `{"pattern":"a"}`, true},
		{&Glob{}, `{"pattern":"*"}`, true},
		{&Identity{}, `{"op":"whoami"}`, true},
		{&History{}, `{"op":"get","id":"s"}`, true},
		{&History{}, `{"op":"rename","id":"s"}`, false},
		{&History{}, `{"op":"recap","id":"s"}`, false},
		{&Context{}, `{"op":"self"}`, true},
		{&Context{}, `{"op":"help","topic":"x"}`, true},
		{&Context{}, `{"op":"compact"}`, false},
		{&Context{}, `{"op":"evict","handles":["r1"]}`, false},
		{&Context{}, `{"op":"wait","ms":10}`, false},
		{&Context{}, `not json`, false},
	} {
		if got := tc.tool.CallReadsOnly(json.RawMessage(tc.input)); got != tc.want {
			t.Errorf("%T %s reads only = %v, want %v", tc.tool, tc.input, got, tc.want)
		}
	}
}

// Every Memory op called a read here is one no read-only scope refuses, and
// every History op is on one list or the other.
func TestCallReadsOnly_ListsAgreeWithTheToolsOwn(t *testing.T) {
	for _, op := range memoryStateReadOps {
		if memoryWriteOps[op] || !slices.Contains(memoryReadOps, op) {
			t.Errorf("Memory op %q is called a read but the tool counts it a write or does not know it", op)
		}
	}
	var schema struct {
		Properties struct {
			Op struct {
				Enum []string `json:"enum"`
			} `json:"op"`
		} `json:"properties"`
	}
	if err := json.Unmarshal((&History{}).InputSchema(), &schema); err != nil {
		t.Fatal(err)
	}
	writes := []string{"rename", "annotate", "pin", "archive", "recap", "resume"}
	if len(schema.Properties.Op.Enum) < 8 {
		t.Fatalf("read %d History ops from the schema", len(schema.Properties.Op.Enum))
	}
	for _, op := range schema.Properties.Op.Enum {
		if slices.Contains(historyReadOps, op) == slices.Contains(writes, op) {
			t.Errorf("History op %q: classify it as a read or a write, exactly once", op)
		}
	}
}
