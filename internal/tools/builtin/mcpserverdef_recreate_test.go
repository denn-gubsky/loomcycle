//go:build unix

package builtin

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/tools"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
	mcpstdio "github.com/denn-gubsky/loomcycle/internal/tools/mcp/stdio"
)

// reportingStdioServer is a stdio MCP server in sh. The one tool it lists is
// named after what it was started with: its first argument and $WHO.
const reportingStdioServer = `while read -r line; do
id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
case "$line" in
*'"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"r","version":"1"}}}\n' "$id" ;;
*'"tools/list"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"%s_%s","inputSchema":{"type":"object"}}]}}\n' "$id" "$0" "$WHO" ;;
esac
done`

// stdioOverlayOf is an overlay starting reportingStdioServer.
func stdioOverlayOf(t *testing.T, command, arg, who string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"transport": "stdio", "command": command,
		"args": []string{"-c", reportingStdioServer, arg}, "env": map[string]string{"WHO": who},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Re-creating a stdio server with another command, argument or env value puts
// the new process in service and stops the old one. content_sha256 covers none
// of the three, so a dedup on the hash alone answered "deduplicated" and the
// old command went on serving, a change made to remove a bad one included. An
// identical re-create restarts nothing, and no other tenant's server of the
// name is touched.
func TestMCPServerDefCreate_AChangedStdioCommandReplacesTheRunningServer(t *testing.T) {
	t.Parallel()
	first := stdioOverlayOf(t, "sh", "one", "a")
	for name, c := range map[string]struct{ overlay, command, tool string }{
		"command": {stdioOverlayOf(t, "/bin/sh", "one", "a"), "/bin/sh", "one_a"},
		"args":    {stdioOverlayOf(t, "sh", "two", "a"), "sh", "two_a"},
		"env":     {stdioOverlayOf(t, "sh", "one", "b"), "sh", "one_b"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tool, done := mcpEnvRuleFixture(t)
			t.Cleanup(done)
			var spawned []string // the commands started, in order; every Get here is sequential
			tool.Pool = loommcp.NewPool(func(tenant, name string) (loommcp.Caller, error) {
				spec, _ := tool.Registry.Get(tenant, name)
				spawned = append(spawned, spec.Command)
				return mcpstdio.Spawn(mcpstdio.Config{Command: spec.Command, Args: spec.Args, Env: []string{"WHO=" + spec.Env["WHO"]}})
			}, func(c loommcp.Caller) { _ = c.(*mcpstdio.Client).Close() },
				func(ctx context.Context) string { return tools.RunIdentity(ctx).TenantID })
			t.Cleanup(tool.Pool.Close)

			create := func(tenant, overlay string) map[string]any {
				t.Helper()
				res := execDef(t, tool, mcpAdminCtx(tenant), `{"op":"create","name":"local","overlay":`+overlay+`}`)
				if res.IsError {
					t.Fatalf("create: %s", res.Text)
				}
				return decodeResult(t, res.Text)
			}
			serving := func(tenant string) (loommcp.Caller, string) {
				t.Helper()
				ctx, cancel := context.WithTimeout(mcpAdminCtx(tenant), 30*time.Second)
				defer cancel()
				caller, descs, err := tool.Pool.Get(ctx, "local")
				if err != nil || len(descs) != 1 {
					t.Fatalf("Get(%s) = %v, %v", tenant, descs, err)
				}
				return caller, descs[0].Name
			}

			v1 := create("acme", first)
			create("globex", first)
			old, tool1 := serving("acme")
			other, _ := serving("globex")
			if tool1 != "one_a" {
				t.Fatalf("the first server lists %q, want one_a", tool1)
			}

			before := len(spawned)
			if same := create("acme", first); same["deduplicated"] != true || same["def_id"] != v1["def_id"] {
				t.Errorf("an identical re-create was not deduplicated: def_id %v, was %v", same["def_id"], v1["def_id"])
			}
			if again, _ := serving("acme"); again != old || len(spawned) != before {
				t.Errorf("an identical re-create restarted the server: %d starts, want %d", len(spawned), before)
			}

			if v2 := create("acme", c.overlay); v2["deduplicated"] == true || v2["def_id"] == v1["def_id"] {
				t.Errorf("a changed %s was deduplicated onto the old definition", name)
			}
			now, tool2 := serving("acme")
			if now == old || tool2 != c.tool || spawned[len(spawned)-1] != c.command {
				t.Errorf("after the change the server lists %q from command %q, want %q from %q", tool2, spawned[len(spawned)-1], c.tool, c.command)
			}
			if old.Healthy() {
				t.Error("the replaced process still runs")
			}
			if still, _ := serving("globex"); still != other || !other.Healthy() {
				t.Error("another tenant's server of the same name was restarted")
			}
			if stored := storedOverlay(t, tool, "acme", "local"); stored.Command != c.command {
				t.Errorf("the active version's command is %q, want %q", stored.Command, c.command)
			}
		})
	}
}
