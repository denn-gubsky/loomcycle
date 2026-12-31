package mcp

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

func callListWalks(t *testing.T, mc *mockConnector, args string) loommcp.CallToolResult {
	t.Helper()
	srv := New(Config{Connector: mc, Logger: discardLogger()})
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_walks","arguments":` + args + `}}` + "\n"
	resps, _ := driveServer(t, srv, in)
	var res loommcp.CallToolResult
	if err := json.Unmarshal(resps[1].Result, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func TestServer_ListWalks_PassesTheFilterAndReturnsThePage(t *testing.T) {
	mc := &mockConnector{listWalksResult: connector.WalkRuns{Runs: []connector.Run{{RunID: "r_w", Team: "dev", Terminal: "done"}}, NextCursor: "c2"}}
	res := callListWalks(t, mc, `{"labels":{"project":"p"},"team":"dev","statuses":["running"],"tenant":"acme","board_chunk_id":"c","board_scope":"tenant","limit":5,"cursor":"c1"}`)
	want := connector.WalkFilter{Labels: map[string]string{"project": "p"}, Team: "dev", Statuses: []string{"running"}, Tenant: "acme", BoardChunkID: "c", BoardScope: "tenant", Limit: 5, Cursor: "c1"}
	if got := mc.listWalksFilter.Load(); !reflect.DeepEqual(got, want) {
		t.Errorf("connector saw %+v, want %+v", got, want)
	}
	if text := res.Content[0].Text; res.IsError || !strings.Contains(text, `"walks"`) || !strings.Contains(text, `"terminal"`) || !strings.Contains(text, "c2") {
		t.Errorf("result = %s, want the walk and its next_cursor", text)
	}
	if text := callListWalks(t, &mockConnector{}, `{}`).Content[0].Text; strings.Contains(text, "null") {
		t.Errorf("an empty listing = %s, want walks: []", text)
	}
	mc = &mockConnector{listWalksErr: fmt.Errorf("%w: no", connector.ErrInvalidWalkFilter)}
	if res := callListWalks(t, mc, `{"limit":500}`); !res.IsError || !strings.Contains(string(res.StructuredContent), "1 to 100") {
		t.Errorf("a bad filter = %+v, want a validation error saying what to send", res)
	}
}
