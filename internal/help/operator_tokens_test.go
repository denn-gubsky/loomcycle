package help

import (
	"os"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// The operator-tokens topic says what a substrate:tenant token does not get.
// The MCP transport must not be in that list: the route table gives it to
// that scope.
func TestOperatorTokensTopic_DoesNotDenyTenantTheMCPTransport(t *testing.T) {
	row, ok := authz.HTTPRouteByPattern("POST /v1/_mcp")
	if !ok || row.Scope != authz.ScopeTenant {
		t.Fatalf("POST /v1/_mcp is no longer a substrate:tenant route (%+v); fix the topic and this test", row)
	}
	body, err := os.ReadFile("builtin/operator-tokens.md")
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(body)), " ")
	if strings.Contains(flat, "no loomcycle-as-MCP-server transport") {
		t.Error("the topic says a substrate:tenant token gets no /v1/_mcp transport; the route table gives it one")
	}
}
