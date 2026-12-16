package builtin

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
	mcphttp "github.com/denn-gubsky/loomcycle/internal/tools/mcp/http"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp/mcptest"
)

// discoveringDef is the fixture with a pool that dials url for every server,
// with the registered definition's headers and discovery.
func discoveringDef(t *testing.T, url string) (*MCPServerDef, context.Context) {
	t.Helper()
	tool, ctx, cleanup := mcpServerDefFixture(t)
	t.Cleanup(cleanup)
	tool.Pool = loommcp.NewPool(func(tenant, name string) (loommcp.Caller, error) {
		spec, _ := tool.Registry.Get(tenant, name)
		return mcphttp.New(mcphttp.Config{
			URL: url, Headers: spec.Headers, AnonymousDiscovery: spec.Discovery == "anonymous",
			CredSubstitute: func(ctx context.Context, s, _ string) (string, []string, error) {
				who := "tenant"
				if tools.RunIdentity(ctx).UserID != "" || tools.AgentName(ctx) != "" {
					who = "caller"
				}
				return strings.ReplaceAll(s, "$cred:key", who), nil, nil
			},
		})
	}, nil, func(ctx context.Context) string { return tools.RunIdentity(ctx).TenantID })
	t.Cleanup(tool.Pool.Close)
	return tool, ctx
}

// discoveryOf is a response's discovery object and discovered count.
func discoveryOf(t *testing.T, res tools.Result) (status, reason string, discovered float64) {
	t.Helper()
	if res.IsError {
		t.Fatalf("refused: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	d, ok := out["discovery"].(map[string]any)
	if !ok {
		t.Fatalf("no discovery in %s", res.Text)
	}
	reason, _ = d["reason"].(string)
	return d["status"].(string), reason, out["discovered"].(float64)
}

// Create and fork say how their discovery went; a failed one still saves the
// definition.
func TestMCPServerDefTool_CreateAndForkReportTheirDiscovery(t *testing.T) {
	up := mcptest.NewServer(t)
	tool, ctx := discoveringDef(t, up.URL)
	for _, tc := range []struct {
		name, input, status, reason string
		discovered                  float64
	}{
		{"create", `{"op":"create","name":"a","overlay":{` + brURL + `}}`, "ok", "", 1},
		{"create, opted out", `{"op":"create","name":"b","discover":false,"overlay":{` + brURL + `}}`, "skipped", "opted_out", 0},
		{"fork, promoted", `{"op":"fork","name":"a","promote":true,"overlay":{"description":"v2"}}`, "ok", "", 1},
		{"fork, not promoted", `{"op":"fork","name":"a","overlay":{"description":"v3"}}`, "skipped", "not_promoted", 0},
		{"fork, opted out", `{"op":"fork","name":"a","promote":true,"discover":false,"overlay":{"description":"v4"}}`, "skipped", "opted_out", 0},
	} {
		status, reason, n := discoveryOf(t, execDef(t, tool, ctx, tc.input))
		if status != tc.status || reason != tc.reason || n != tc.discovered {
			t.Errorf("%s: %s/%s, discovered %v; want %s/%s, %v", tc.name, status, reason, n, tc.status, tc.reason, tc.discovered)
		}
	}

	// The list does not fit the cap the definition itself fits.
	tool.MaxDefinitionBytes = 150
	if status, reason, n := discoveryOf(t, execDef(t, tool, ctx, `{"op":"create","name":"big","overlay":{`+brURL+`}}`)); status != "failed" || reason != "too_large" || n != 0 {
		t.Errorf("over the cap: %s/%s, discovered %v; want failed/too_large", status, reason, n)
	}
}

// A refused discovery is reported by its code on create, fork and rediscover,
// with none of the server's words, its URL or the header.
func TestMCPServerDefTool_AFailedDiscoveryIsReportedByItsReason(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "SECRET-UPSTREAM-WORDS", http.StatusUnauthorized)
	}))
	t.Cleanup(up.Close)
	tool, ctx := discoveringDef(t, up.URL)

	created := execDef(t, tool, ctx, `{"op":"create","name":"a","overlay":{`+brURL+`,"headers":{"X-Api-Key":"$cred:key"}}}`)
	forked := execDef(t, tool, ctx, `{"op":"fork","name":"a","promote":true,"overlay":{"description":"v2"}}`)
	for _, res := range []tools.Result{created, forked} {
		if status, reason, n := discoveryOf(t, res); status != "failed" || reason != "auth_rejected" || n != 0 {
			t.Errorf("%s/%s, discovered %v; want failed/auth_rejected", status, reason, n)
		}
	}
	if got := storedOverlay(t, tool, "", "a").Description; got != "v2" {
		t.Errorf("the failed discovery did not keep the fork: description %q", got)
	}
	again := execDef(t, tool, ctx, `{"op":"rediscover","name":"a"}`)
	if !again.IsError || !strings.Contains(again.Text, "(auth_rejected)") || !strings.Contains(again.Text, "the tenant's stored credential") {
		t.Errorf("rediscover = %s, want an error with the code and whose credential to check", again.Text)
	}
	// create and fork echo the definition, the header as its author wrote it;
	// up's own address is not in it (the pool dials it whatever the url says).
	for _, res := range []tools.Result{created, forked, again} {
		for _, leak := range []string{"SECRET-UPSTREAM-WORDS", strings.TrimPrefix(up.URL, "http://")} {
			if strings.Contains(res.Text, leak) {
				t.Errorf("the answer holds %q: %s", leak, res.Text)
			}
		}
	}
	if strings.Contains(again.Text, "X-Api-Key") {
		t.Errorf("rediscover's error names the header: %s", again.Text)
	}
}

// The author's own credential does not list a server's tools for the tenant:
// the tenant's does, or with discovery: anonymous none.
func TestMCPServerDefTool_DiscoveryUsesTheDefinitionsIdentity(t *testing.T) {
	up := mcptest.NewServer(t)
	tool, ctx := discoveringDef(t, up.URL)
	ident := tools.RunIdentity(ctx)
	ident.UserID = "alice"
	ctx = tools.WithAgentName(tools.WithRunIdentity(ctx, ident), "author")
	headers := `"headers":{"Authorization":"Bearer $cred:key","X-Env":"prod"}`

	for _, tc := range []struct{ input, auth string }{
		{`{"op":"create","name":"a","overlay":{` + brURL + `,` + headers + `}}`, "Bearer tenant"},
		{`{"op":"rediscover","name":"a"}`, "Bearer tenant"},
		{`{"op":"fork","name":"a","promote":true,"overlay":{"discovery":"anonymous"}}`, ""},
		{`{"op":"rediscover","name":"a"}`, ""},
		{`{"op":"create","name":"b","overlay":{` + brURL + `,"discovery":"anonymous",` + headers + `}}`, ""},
	} {
		if res := execDef(t, tool, ctx, tc.input); res.IsError {
			t.Fatalf("%s: %s", tc.input, res.Text)
		}
		for _, method := range []string{"initialize", "tools/list"} {
			got := up.Requests(method)
			last := got[len(got)-1].Header
			if last.Get("Authorization") != tc.auth || last.Get("X-Env") != "prod" {
				t.Errorf("%s: %s carried Authorization %q and X-Env %q, want %q and prod", tc.input, method, last.Get("Authorization"), last.Get("X-Env"), tc.auth)
			}
		}
	}
}

// The setting reaches the stored body, the registry the pool builds from, a
// fresh boot's registry, the run-time lookup shape and a fork that does not
// restate it; tenant, spelled out, resets it.
func TestMCPServerDefTool_DiscoveryRoundTrips(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()
	check := func(step, want string) {
		t.Helper()
		if got := storedOverlay(t, tool, "", "a").Discovery; got != want {
			t.Errorf("%s: stored %q, want %q", step, got, want)
		}
		if spec, ok := tool.Registry.Get("", "a"); !ok || spec.Discovery != want {
			t.Errorf("%s: registry %+v, want %q", step, spec, want)
		}
		row, err := tool.Store.MCPServerDefGetActive(context.Background(), "", "a")
		if err != nil {
			t.Fatal(err)
		}
		var sub lookup.SubstrateMCPServer
		if err := json.Unmarshal(row.Definition, &sub); err != nil || sub.Discovery != want {
			t.Errorf("%s: lookup shape %q (%v), want %q", step, sub.Discovery, err, want)
		}
		reg := loommcp.NewDynamicRegistry()
		if _, err := RehydrateMCPRegistry(context.Background(), tool.Store, tool.Cfg.MCPServers, reg, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		if spec, ok := reg.Get("", "a"); !ok || spec.Discovery != want {
			t.Errorf("%s: rehydrated %+v, want %q", step, spec, want)
		}
	}
	createDefFor(t, tool, ctx, "a", `{`+brURL+`,"discovery":"anonymous"}`)
	check("create", "anonymous")
	execDef(t, tool, ctx, `{"op":"fork","name":"a","promote":true,"overlay":{"description":"v2"}}`)
	check("fork that does not restate it", "anonymous")
	execDef(t, tool, ctx, `{"op":"fork","name":"a","promote":true,"overlay":{"discovery":"tenant"}}`)
	check("fork back to tenant", "tenant")
}

// The setting is content, so a changed one is a new version; the default
// spelled out is not. An unset one leaves no key in the stored body.
func TestMCPServerDefTool_DiscoveryIsContentOnlyWhenNotTheDefault(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()
	create := func(extra string) map[string]any {
		t.Helper()
		res := execDef(t, tool, ctx, `{"op":"create","name":"a","overlay":{`+brURL+extra+`}}`)
		if res.IsError {
			t.Fatal(res.Text)
		}
		return decodeResult(t, res.Text)
	}
	first := create("")
	row, err := tool.Store.MCPServerDefGetActive(context.Background(), "", "a")
	if err != nil || strings.Contains(string(row.Definition), "discovery") {
		t.Errorf("an unset discovery is in the stored body: %s (%v)", row.Definition, err)
	}
	if same := create(`,"discovery":"tenant"`); same["deduplicated"] != true || same["content_sha256"] != first["content_sha256"] {
		t.Errorf("the default spelled out is other content: %v", same)
	}
	if other := create(`,"discovery":"anonymous"`); other["deduplicated"] == true || other["content_sha256"] == first["content_sha256"] {
		t.Errorf("anonymous was taken for the default: %v", other)
	}
}

func TestMCPServerDefTool_AnUnknownDiscoveryIsRefused(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()
	createDefFor(t, tool, ctx, "a", `{`+brURL+`}`)
	for _, input := range []string{
		`{"op":"create","name":"b","overlay":{` + brURL + `,"discovery":"nobody"}}`,
		`{"op":"fork","name":"a","overlay":{"discovery":"nobody"}}`,
	} {
		if res := execDef(t, tool, ctx, input); !res.IsError || !strings.Contains(res.Text, `discovery "nobody"`) {
			t.Errorf("%s: %s", input, res.Text)
		}
	}
	if err := MCPServerDefBodyValidator(tool.Cfg)(json.RawMessage(`{` + brURL + `,"discovery":"nobody"}`)); err == nil || !strings.Contains(err.Error(), "discovery") {
		t.Errorf("restore validator: %v", err)
	}
}
