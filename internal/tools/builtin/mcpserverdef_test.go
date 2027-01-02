package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
	mcphttp "github.com/denn-gubsky/loomcycle/internal/tools/mcp/http"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp/mcptest"
)

// mcpServerDefFixture builds an MCPServerDef tool over in-memory
// SQLite + a stub Config with a permissive host allowlist. Returns
// the tool + a permissive operator ctx + cleanup.
func mcpServerDefFixture(t *testing.T) (*MCPServerDef, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	cfg := &config.Config{
		Env: config.Env{
			HTTPHostAllowlist: []string{"n8n.example.com", "internal.example", "localhost"},
		},
		MCPServers: map[string]config.MCPServer{
			"yaml-stable": {Transport: "http", URL: "https://yaml.example/mcp"},
		},
	}
	tool := &MCPServerDef{
		Store:               s,
		Cfg:                 cfg,
		Registry:            loommcp.NewDynamicRegistry(),
		Pool:                nil, // tests don't exercise the pool surface
		MaxDefinitionBytes:  131072,
		MaxDescriptionBytes: 8192,
	}
	// The operator: an off-run call on a surface with no authentication (the
	// open-mode / stdio marker), so an env reference in a header is allowed.
	ctx := tools.WithUnauthenticatedOperator(
		tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_admin"}))
	return tool, ctx, func() { _ = s.Close() }
}

func TestMCPServerDefTool_CreateRefusedOverStaticName(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"yaml-stable","overlay":{"transport":"http","url":"https://n8n.example.com/mcp"}}`))
	if !res.IsError {
		t.Fatalf("create over static yaml name should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "static cfg.MCPServers") {
		t.Errorf("refusal should mention static; got %s", res.Text)
	}
}

func TestMCPServerDefTool_CreateRefusedOnStdioTransport(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bad-stdio","overlay":{"transport":"stdio","command":"x"}}`))
	if !res.IsError {
		t.Fatalf("create with stdio transport should refuse by default; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "stdio") {
		t.Errorf("refusal should mention stdio; got %s", res.Text)
	}
	// F31: the refusal must name the opt-in flag so operators can discover it.
	if !strings.Contains(res.Text, "LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO") {
		t.Errorf("refusal should name LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO; got %s", res.Text)
	}
}

// TestMCPServerDefTool_CreateStdioAllowedWithFlag is the F31 regression: with
// LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO set, a stdio server registers and its
// command/args/env round-trip into the pool registry the build callback reads.
func TestMCPServerDefTool_CreateStdioAllowedWithFlag(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()
	tool.Cfg.Env.MCPAllowDynamicStdio = true // operator opt-in

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"local-mcp","overlay":{"transport":"stdio","command":"my-mcp","args":["--serve"],"env":{"FOO":"bar"}}}`))
	if res.IsError {
		t.Fatalf("create stdio with flag on: %s", res.Text)
	}
	spec, ok := tool.Registry.Get("", "local-mcp")
	if !ok {
		t.Fatalf("registry missing local-mcp after create")
	}
	if spec.Transport != "stdio" || spec.Command != "my-mcp" {
		t.Errorf("spec = %+v, want transport=stdio command=my-mcp", spec)
	}
	if len(spec.Args) != 1 || spec.Args[0] != "--serve" {
		t.Errorf("spec.Args = %v, want [--serve]", spec.Args)
	}
	if spec.Env["FOO"] != "bar" {
		t.Errorf("spec.Env = %v, want FOO=bar", spec.Env)
	}
}

// TestMCPServerDefTool_CreateStdioRequiresCommand — even with the flag on, a
// stdio overlay with no command is refused (nothing to spawn).
func TestMCPServerDefTool_CreateStdioRequiresCommand(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()
	tool.Cfg.Env.MCPAllowDynamicStdio = true

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"no-cmd","overlay":{"transport":"stdio"}}`))
	if !res.IsError {
		t.Fatalf("stdio without command should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "command") {
		t.Errorf("refusal should mention command; got %s", res.Text)
	}
}

func TestMCPServerDefTool_CreateRefusedOnHostNotInAllowlist(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bad-host","overlay":{"transport":"http","url":"https://evil.example.org/mcp"}}`))
	if !res.IsError {
		t.Fatalf("create with disallowed host should refuse; got %s", res.Text)
	}
	if !strings.Contains(res.Text, "allowlist") {
		t.Errorf("refusal should mention allowlist; got %s", res.Text)
	}
}

// TestMCPServerDefTool_CreateAllowsPrivateAllowlistHost pins the fix for the
// dynamic-loopback-registration gap. A runtime `create` whose URL host is an
// operator-blessed loopback (HTTPPrivateHostAllowlist) must succeed even when
// that host is NOT in the general HTTPHostAllowlist — a self-hosted
// `http://localhost:3000/api/mcp` callback shouldn't force the operator to
// widen the general SSRF floor. This is the create-time/dial-time alignment:
// the HTTP tool already exempts private-allowlisted hosts at dial time.
//
// Fails on the pre-fix code, where hostAllowed consulted only
// HTTPHostAllowlist, so a loopback host blessed only via the private
// allowlist was refused at create (fail-soft → no mcp__jobs__* tools).
func TestMCPServerDefTool_CreateAllowsPrivateAllowlistHost(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()
	// Loopback host blessed ONLY in the private allowlist — deliberately
	// absent from the general floor.
	tool.Cfg.Env.HTTPHostAllowlist = []string{"n8n.example.com"}
	tool.Cfg.Env.HTTPPrivateHostAllowlist = []string{"localhost", "127.0.0.1"}

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"jobs","overlay":{"transport":"http","url":"http://localhost:3000/api/mcp"}}`))
	if res.IsError {
		t.Fatalf("loopback host blessed via HTTPPrivateHostAllowlist should be allowed at create; got: %s", res.Text)
	}

	// Negative control: a private host in NEITHER allowlist is still refused
	// — the SSRF floor is preserved, only the operator-declared private
	// exemption is honoured.
	res2, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"sneaky","overlay":{"transport":"http","url":"http://10.0.0.5:9000/mcp"}}`))
	if !res2.IsError {
		t.Errorf("private host in neither allowlist must still be refused; got: %s", res2.Text)
	}
}

// TestMCPServerDefTool_CreateAllowsIPInPrivateAllowlistCIDR: an operator who
// vouched for a whole tailnet with one CIDR entry can register an MCP server by
// its tailnet IP, the same address the dial guard will admit; an IP outside the
// range is still refused.
func TestMCPServerDefTool_CreateAllowsIPInPrivateAllowlistCIDR(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()
	tool.Cfg.Env.HTTPHostAllowlist = []string{"n8n.example.com"}
	tool.Cfg.Env.HTTPPrivateHostAllowlist = []string{"100.64.0.0/10"}

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"tailnet","overlay":{"transport":"http","url":"http://100.101.102.103:3000/mcp"}}`))
	if res.IsError {
		t.Fatalf("tailnet IP inside the private CIDR entry should be allowed at create; got: %s", res.Text)
	}
	res2, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"outside","overlay":{"transport":"http","url":"http://10.0.0.5:9000/mcp"}}`))
	if !res2.IsError {
		t.Errorf("an IP outside the private CIDR entry must still be refused; got: %s", res2.Text)
	}
}

// TestMCPServerDefTool_HostAllowlistMatchesCanonical pins the contract
// that this tool's allowlist semantics MATCH the canonical hostAllowed
// helper used by HTTP + WebFetch. Specifically: a bare allowlist entry
// "n8n.example.com" must also permit subdomains ("api.n8n.example.com")
// — the same behaviour an operator gets when the agent calls the URL
// via the HTTP tool. The previous bespoke matcher in this file required
// a leading dot for subdomain expansion and produced silent allow/deny
// divergence between the two tools on identical operator config.
func TestMCPServerDefTool_HostAllowlistMatchesCanonical(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	cases := []struct {
		name      string
		url       string
		shouldOK  bool
		shouldHit string
	}{
		// Bare entry "n8n.example.com" — exact + subdomain.
		{"bare-exact", "https://n8n.example.com/mcp", true, ""},
		{"bare-subdomain", "https://api.n8n.example.com/mcp", true, ""},
		// Bare entry "internal.example" — exact + subdomain (same rule).
		{"bare-exact-2", "https://internal.example/mcp", true, ""},
		{"bare-subdomain-2", "https://api.internal.example/mcp", true, ""},
		// Not on the list.
		{"unrelated-host", "https://evil.example.org/mcp", false, "allowlist"},
		// The classic "evil-prefix" attack the canonical matcher's
		// dot-anchored suffix is designed to defeat.
		{"prefix-attack", "https://evilexample.com/mcp", false, "allowlist"},
	}
	for i, tc := range cases {
		body := []byte(`{"op":"create","name":"probe-` + tc.name + `","overlay":{"transport":"http","url":"` + tc.url + `"}}`)
		res, _ := tool.Execute(ctx, body)
		gotOK := !res.IsError
		if gotOK != tc.shouldOK {
			t.Errorf("case %d %q (url=%s): IsError=%v want shouldOK=%v body=%s",
				i, tc.name, tc.url, res.IsError, tc.shouldOK, res.Text)
		}
		if !tc.shouldOK && tc.shouldHit != "" && !strings.Contains(res.Text, tc.shouldHit) {
			t.Errorf("case %d %q: refusal should mention %q; got %s", i, tc.name, tc.shouldHit, res.Text)
		}
	}
}

func TestMCPServerDefTool_CreateHappyPath(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"n8n-mailgun","overlay":{"transport":"streamable-http","url":"https://n8n.example.com/mcp/abc","headers":{"Authorization":"Bearer ${LOOMCYCLE_N8N_TOKEN}"}},"description":"n8n via MCP Server Trigger"}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if name, _ := out["name"].(string); name != "n8n-mailgun" {
		t.Errorf("name = %v, want n8n-mailgun", out["name"])
	}
	if h, _ := out["content_sha256"].(string); !strings.HasPrefix(h, "sha256:") {
		t.Errorf("content_sha256 = %v", out["content_sha256"])
	}
	if promoted, _ := out["promoted"].(bool); !promoted {
		t.Error("create should default to promoted=true")
	}
	// Registry should now hold the entry.
	spec, ok := tool.Registry.Get("", "n8n-mailgun")
	if !ok {
		t.Fatal("registry doesn't have the new entry")
	}
	if spec.Transport != "streamable-http" || spec.URL != "https://n8n.example.com/mcp/abc" {
		t.Errorf("registry spec wrong: %+v", spec)
	}
}

func TestMCPServerDefTool_VerifyMatchesOnSameHash(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	createRes, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"n8n-x","overlay":{"transport":"http","url":"https://n8n.example.com/mcp"}}`))
	deployedHash := decodeResult(t, createRes.Text)["content_sha256"].(string)

	verifyRes, _ := tool.Execute(ctx, json.RawMessage(`{"op":"verify","name":"n8n-x","content_sha256":"`+deployedHash+`"}`))
	if verifyRes.IsError {
		t.Fatalf("verify: %s", verifyRes.Text)
	}
	out := decodeResult(t, verifyRes.Text)
	if matches, _ := out["matches"].(bool); !matches {
		t.Errorf("matches = false: %+v", out)
	}
	if deployed, _ := out["deployed"].(bool); !deployed {
		t.Error("deployed = false")
	}
}

func TestMCPServerDefTool_VerifyFalseOnUnknownName(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"verify","name":"never-existed","content_sha256":"sha256:abc"}`))
	if res.IsError {
		t.Fatalf("verify: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if m, _ := out["matches"].(bool); m {
		t.Error("matches=true on unknown name")
	}
	if d, _ := out["deployed"].(bool); d {
		t.Error("deployed=true on unknown name")
	}
}

func TestMCPServerDefTool_RetireRemovesFromRegistry(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	createRes, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"n8n-retire","overlay":{"transport":"http","url":"https://n8n.example.com/mcp"}}`))
	defID := decodeResult(t, createRes.Text)["def_id"].(string)
	if _, ok := tool.Registry.Get("", "n8n-retire"); !ok {
		t.Fatal("registry should have the entry after create")
	}

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"retire","def_id":"`+defID+`","retired":true}`))
	if res.IsError {
		t.Fatalf("retire: %s", res.Text)
	}
	if _, ok := tool.Registry.Get("", "n8n-retire"); ok {
		t.Error("registry should NOT have the entry after retiring the active version")
	}
}

func TestMCPServerDefTool_GetSurfacesContentSHA256(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	createRes, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"n8n-y","overlay":{"transport":"http","url":"https://n8n.example.com/mcp"}}`))
	defID := decodeResult(t, createRes.Text)["def_id"].(string)

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"get","def_id":"`+defID+`"}`))
	if res.IsError {
		t.Fatalf("get: %s", res.Text)
	}
	if h, _ := decodeResult(t, res.Text)["content_sha256"].(string); !strings.HasPrefix(h, "sha256:") {
		t.Errorf("get missing content_sha256")
	}
}

// TestMCPServerDefTool_CreateIdempotentOnSameContent — re-creating identical
// content (a consumer blindly re-registering on every restart) is a no-op:
// it returns the active def with deduplicated=true and mints NO new version.
func TestMCPServerDefTool_CreateIdempotentOnSameContent(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	body := `{"op":"create","name":"jobs","overlay":{"transport":"http","url":"http://internal.example/mcp","headers":{"Authorization":"Bearer ${run.credentials.jobs:-${LOOMCYCLE_X}}"}}}`
	if r, _ := tool.Execute(ctx, json.RawMessage(body)); r.IsError {
		t.Fatalf("first create: %s", r.Text)
	}
	r2, _ := tool.Execute(ctx, json.RawMessage(body))
	if r2.IsError {
		t.Fatalf("second create: %s", r2.Text)
	}
	if decodeResult(t, r2.Text)["deduplicated"] != true {
		t.Errorf("identical re-create should be a dedup no-op; got %s", r2.Text)
	}
	lr, _ := tool.Execute(ctx, json.RawMessage(`{"op":"list","name":"jobs"}`))
	vs, _ := decodeResult(t, lr.Text)["versions"].([]any)
	if len(vs) != 1 {
		t.Errorf("identical re-create must not mint a new version; got %d", len(vs))
	}
}

// TestMCPServerDefTool_RediscoverNoopOnUnchangedTools — rediscover mints a new
// version only when the peer's tool surface actually changes. The first
// rediscover (none → check_user) mints; a second with the same tools is a
// no-op (deduplicated=true), so re-discovery on every boot doesn't spam.
func TestMCPServerDefTool_RediscoverNoopOnUnchangedTools(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	srv := mcptest.NewServer(t, mcptest.WithToolName("check_user"))
	tool.Cfg.Env.HTTPHostAllowlist = append(tool.Cfg.Env.HTTPHostAllowlist, "127.0.0.1")
	tool.Pool = loommcp.NewPool(
		func(_, name string) (loommcp.Caller, error) { return mcphttp.New(mcphttp.Config{URL: srv.URL}) },
		func(c loommcp.Caller) {},
		nil,
	)
	t.Cleanup(tool.Pool.Close)

	// create now auto-discovers (discovery-on-ingestion) → v1 already carries
	// check_user, so a subsequent rediscover with the SAME surface is a no-op.
	if r, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"jobs","overlay":{"transport":"http","url":"`+srv.URL+`"}}`)); r.IsError {
		t.Fatalf("create: %s", r.Text)
	}
	r2, _ := tool.Execute(ctx, json.RawMessage(`{"op":"rediscover","name":"jobs"}`))
	if r2.IsError {
		t.Fatalf("rediscover: %s", r2.Text)
	}
	if decodeResult(t, r2.Text)["deduplicated"] != true {
		t.Errorf("rediscover with unchanged tools should be a no-op; got %s", r2.Text)
	}
	lr, _ := tool.Execute(ctx, json.RawMessage(`{"op":"list","name":"jobs"}`))
	vs, _ := decodeResult(t, lr.Text)["versions"].([]any)
	if len(vs) != 1 { // create auto-discovered v1; the unchanged rediscover adds nothing
		t.Errorf("auto-discovery + unchanged rediscover must leave 1 version; got %d (want 1)", len(vs))
	}
}

// mcpToolPoolFixture wires a fixture's Pool to a fake MCP server exposing one
// named tool, allowlists 127.0.0.1, and returns the server URL. Shared by the
// discovery-on-ingestion tests.
func mcpToolPoolFixture(t *testing.T, tool *MCPServerDef, toolName string) string {
	t.Helper()
	srv := mcptest.NewServer(t, mcptest.WithToolName(toolName))
	tool.Cfg.Env.HTTPHostAllowlist = append(tool.Cfg.Env.HTTPHostAllowlist, "127.0.0.1")
	tool.Pool = loommcp.NewPool(
		func(_, name string) (loommcp.Caller, error) { return mcphttp.New(mcphttp.Config{URL: srv.URL}) },
		func(c loommcp.Caller) {},
		nil,
	)
	t.Cleanup(tool.Pool.Close)
	return srv.URL
}

// TestMCPServerDefTool_CreateAutoDiscoversTools pins discovery-on-ingestion:
// a create against a reachable peer populates discovered_tools in v1 itself —
// no separate rediscover. Fails on the pre-feature code, which stored v1 with
// empty discovered_tools (the UI's "no tools cached" state until rediscover).
func TestMCPServerDefTool_CreateAutoDiscoversTools(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()
	url := mcpToolPoolFixture(t, tool, "check_user")

	cr, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"jobs","overlay":{"transport":"http","url":"`+url+`"}}`))
	if cr.IsError {
		t.Fatalf("create: %s", cr.Text)
	}
	out := decodeResult(t, cr.Text)
	if out["discovered"] != float64(1) {
		t.Errorf("create should report discovered=1; got %v", out["discovered"])
	}
	defID := out["def_id"].(string)
	gr, _ := tool.Execute(ctx, json.RawMessage(`{"op":"get","def_id":"`+defID+`"}`))
	def, _ := decodeResult(t, gr.Text)["definition"].(map[string]any)
	dt, _ := def["discovered_tools"].([]any)
	if len(dt) != 1 {
		t.Fatalf("v1 definition should carry 1 discovered tool; got %v", def["discovered_tools"])
	}
	if first, _ := dt[0].(map[string]any); first["name"] != "check_user" {
		t.Errorf("discovered tool name = %v, want check_user", dt[0])
	}
}

// TestMCPServerDefTool_CreateDiscoverOptOut pins discover:false — a metadata-
// only registration that skips the handshake even with a reachable peer.
func TestMCPServerDefTool_CreateDiscoverOptOut(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()
	url := mcpToolPoolFixture(t, tool, "check_user")

	cr, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"jobs","discover":false,"overlay":{"transport":"http","url":"`+url+`"}}`))
	if cr.IsError {
		t.Fatalf("create: %s", cr.Text)
	}
	out := decodeResult(t, cr.Text)
	if out["discovered"] != float64(0) {
		t.Errorf("discover:false should report discovered=0; got %v", out["discovered"])
	}
	def, _ := out["definition"].(map[string]any)
	if dt, ok := def["discovered_tools"]; ok && dt != nil {
		t.Errorf("discover:false should leave discovered_tools unset; got %v", dt)
	}
}

// TestMCPServerDefTool_CreateDiscoveryBestEffortOnUnreachable pins that an
// unreachable peer does NOT fail the create — it registers metadata-only and
// self-heals via lazy registration on first call. A caller factory that
// errors immediately stands in for the dead peer (no 30s timeout).
func TestMCPServerDefTool_CreateDiscoveryBestEffortOnUnreachable(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()
	tool.Cfg.Env.HTTPHostAllowlist = append(tool.Cfg.Env.HTTPHostAllowlist, "127.0.0.1")
	tool.Pool = loommcp.NewPool(
		func(_, name string) (loommcp.Caller, error) { return nil, fmt.Errorf("connection refused") },
		func(c loommcp.Caller) {},
		nil,
	)
	t.Cleanup(tool.Pool.Close)

	cr, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"jobs","overlay":{"transport":"http","url":"http://127.0.0.1:1/mcp"}}`))
	if cr.IsError {
		t.Fatalf("unreachable peer must not fail create (best-effort discovery); got %s", cr.Text)
	}
	if decodeResult(t, cr.Text)["discovered"] != float64(0) {
		t.Errorf("unreachable discovery should report discovered=0")
	}
}

// TestCanonicalTools_OrderAndWhitespaceInsensitive pins the rediscover-dedup
// comparison: tool order and input_schema JSON formatting/key-order must not
// register as a change, but a genuinely different schema must.
func TestCanonicalTools_OrderAndWhitespaceInsensitive(t *testing.T) {
	a := []toolDescriptor{
		{Name: "b", InputSchema: json.RawMessage(`{"type":"object","x":1}`)},
		{Name: "a", InputSchema: json.RawMessage(`{ "type" : "object" }`)},
	}
	b := []toolDescriptor{
		{Name: "a", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "b", InputSchema: json.RawMessage(`{"x":1,"type":"object"}`)},
	}
	if canonicalTools(a) != canonicalTools(b) {
		t.Errorf("reordered + reformatted identical tools should be canonically equal:\n a=%s\n b=%s", canonicalTools(a), canonicalTools(b))
	}
	c := []toolDescriptor{{Name: "a", InputSchema: json.RawMessage(`{"type":"string"}`)}}
	if canonicalTools(a) == canonicalTools(c) {
		t.Error("genuinely different tool sets must not compare equal")
	}
}

// TestMCPServerDefTool_CreateStoresEnvReferenceNotValue is the F32 regression:
// a dynamically-registered http MCP server must persist the ${LOOMCYCLE_*}
// REFERENCE in mcp_server_defs.content, never the resolved secret. An earlier
// revision expanded url/headers at create (buildDefinition), baking the live
// token into the stored def + content_sha256 — readable at rest in the DB /
// backups / snapshots. Expansion now happens at DIAL time (cmd/loomcycle/
// main.go pool callback); the disk keeps only the reference.
//
// The test also asserts that re-applying config.ExpandEnv to the stored value
// (exactly what the pool callback does at dial) still flattens the inner
// ${LOOMCYCLE_*} while leaving the outer ${run.*} token for the request-time
// substituter — i.e. the relocation preserves the behaviour the old baking
// protected (substitute.go's lazy `.*?` would otherwise truncate on a nested
// `}`; see internal/tools/mcp/http/substitute.go:14).
//
// Fails on the pre-F32 code, which stored the resolved value: the
// reference-equality asserts below would see the baked token instead.
func TestMCPServerDefTool_CreateStoresEnvReferenceNotValue(t *testing.T) {
	t.Setenv("LOOMCYCLE_JOBS_SEARCH_API_TOKEN", "tok-abc123")
	t.Setenv("LOOMCYCLE_JOBS_MCP_HOST", "internal.example") // in the fixture allowlist

	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	body := `{"op":"create","name":"jobs","overlay":{` +
		`"transport":"http",` +
		`"url":"https://${LOOMCYCLE_JOBS_MCP_HOST}/mcp",` +
		`"headers":{"Authorization":"Bearer ${run.credentials.jobs:-${LOOMCYCLE_JOBS_SEARCH_API_TOKEN}}"}}}`
	res, _ := tool.Execute(ctx, json.RawMessage(body))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}

	active, err := tool.Store.MCPServerDefGetActive(ctx, "", "jobs")
	if err != nil {
		t.Fatalf("GetActive: %v", err)
	}
	var ov mcpServerOverlay
	if err := json.Unmarshal(active.Definition, &ov); err != nil {
		t.Fatalf("unmarshal definition: %v", err)
	}

	// 1. The stored def keeps the references — no secret at rest.
	if want := "https://${LOOMCYCLE_JOBS_MCP_HOST}/mcp"; ov.URL != want {
		t.Errorf("stored URL should keep the env reference:\n got: %q\nwant: %q", ov.URL, want)
	}
	gotHdr := ov.Headers["Authorization"]
	if want := "Bearer ${run.credentials.jobs:-${LOOMCYCLE_JOBS_SEARCH_API_TOKEN}}"; gotHdr != want {
		t.Errorf("stored header should keep the env reference:\n got: %q\nwant: %q", gotHdr, want)
	}
	// The resolved secret must NOT appear anywhere in the persisted content.
	if strings.Contains(string(active.Definition), "tok-abc123") {
		t.Fatalf("resolved token leaked into stored def content: %s", active.Definition)
	}

	// 2. The relocated dial-time expansion still flattens the inner LOOMCYCLE
	//    var, leaving the outer ${run.*} token for request-time substitution.
	if got, want := config.ExpandEnv(ov.URL), "https://internal.example/mcp"; got != want {
		t.Errorf("dial-time URL expansion: got %q, want %q", got, want)
	}
	if got, want := config.ExpandEnv(gotHdr), "Bearer ${run.credentials.jobs:-tok-abc123}"; got != want {
		t.Errorf("dial-time header expansion: got %q, want %q", got, want)
	}
}

// TestMCPServerDefTool_ContentSHAStableAcrossTokenRotation pins F32's other
// win: because the def stores the ${ref} (not the value), content_sha256 is
// computed over the reference and no longer churns when the underlying secret
// rotates. On the pre-F32 code the baked value changed with the env, so the
// two hashes differed (and the resolved token sat in the stored def).
func TestMCPServerDefTool_ContentSHAStableAcrossTokenRotation(t *testing.T) {
	tool, _, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	overlay := json.RawMessage(`{"transport":"http","url":"https://internal.example/mcp","headers":{"Authorization":"Bearer ${LOOMCYCLE_JOBS_SEARCH_API_TOKEN}"}}`)

	t.Setenv("LOOMCYCLE_JOBS_SEARCH_API_TOKEN", "tok-AAAAAAAA")
	defA, err := tool.buildDefinition("", overlay)
	if err != nil {
		t.Fatalf("buildDefinition A: %v", err)
	}
	shaA := signFromMCPServerOverlay("jobs", defA)

	t.Setenv("LOOMCYCLE_JOBS_SEARCH_API_TOKEN", "tok-BBBBBBBB-rotated")
	defB, err := tool.buildDefinition("", overlay)
	if err != nil {
		t.Fatalf("buildDefinition B: %v", err)
	}
	shaB := signFromMCPServerOverlay("jobs", defB)

	if shaA != shaB {
		t.Fatalf("content_sha256 changed on token rotation (secret baked into content): %s vs %s", shaA, shaB)
	}
	if strings.Contains(defA.Headers["Authorization"], "tok-AAAAAAAA") {
		t.Errorf("resolved token baked into stored def: %q", defA.Headers["Authorization"])
	}
}

// TestMCPServerDefTool_HostCheckedAfterExpand guards that F32's reference
// storage did not break the host-allowlist gate: validateOverlay expands the
// ${...} URL transiently (in-memory, for the host extraction only) so a URL
// resolving to an allowlisted host is admitted and one resolving off-allowlist
// is refused — while the persisted def still keeps the reference.
func TestMCPServerDefTool_HostCheckedAfterExpand(t *testing.T) {
	tool, ctx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	t.Setenv("LOOMCYCLE_OK_HOST", "internal.example") // allowlisted in the fixture
	t.Setenv("LOOMCYCLE_BAD_HOST", "evil.example")    // NOT allowlisted

	ok, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"ok-host","overlay":{"transport":"http","url":"https://${LOOMCYCLE_OK_HOST}/mcp"}}`))
	if ok.IsError {
		t.Fatalf("allowlisted resolved host should pass: %s", ok.Text)
	}
	active, err := tool.Store.MCPServerDefGetActive(ctx, "", "ok-host")
	if err != nil {
		t.Fatalf("GetActive: %v", err)
	}
	var ov mcpServerOverlay
	if err := json.Unmarshal(active.Definition, &ov); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if want := "https://${LOOMCYCLE_OK_HOST}/mcp"; ov.URL != want {
		t.Errorf("admitted def should still store the reference: got %q want %q", ov.URL, want)
	}

	bad, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bad-host","overlay":{"transport":"http","url":"https://${LOOMCYCLE_BAD_HOST}/mcp"}}`))
	if !bad.IsError {
		t.Fatalf("off-allowlist resolved host should refuse; got %s", bad.Text)
	}
	if !strings.Contains(bad.Text, "not in") {
		t.Errorf("refusal should mention the allowlist; got %s", bad.Text)
	}
}

// TestMCPServerDefTool_TenantIsolationGetListRetirePromote — RFC N FIX
// 3-mcp. The get / list / retire / promote ops were tenant-blind: get and
// retire are by-def_id global mutations, list returns rows across ALL
// tenants, and promote keyed SetActive/Registry/Pool on the def's OWN
// tenant (so the store's "def belongs to passed tenant" check always
// passed — it never compared the CALLER's tenant). A caller in tenant A
// could read, enumerate, retire, and promote (and evict the pooled client
// of) defs owned by tenant B.
//
// Two tenant contexts over the SAME tool/store. The only thing keeping
// them apart is the row-TenantID guards added by FIX 3-mcp. Pre-fix: get
// returns B's body, list returns B's versions/names, retire mutates B's
// row, promote repoints B's active pointer + evicts B's pool entry — all
// from a tenant-A caller.
func TestMCPServerDefTool_TenantIsolationGetListRetirePromote(t *testing.T) {
	tool, baseCtx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	ctxA := tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "tenant-a"})
	ctxB := tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "tenant-b"})

	// Create a def under tenant B (a non-yaml name so the static-collision
	// refusal doesn't fire).
	res, _ := tool.Execute(ctxB, json.RawMessage(`{"op":"create","name":"b-only","overlay":{"transport":"http","url":"https://n8n.example.com/mcp"}}`))
	if res.IsError {
		t.Fatalf("create under B: %s", res.Text)
	}
	defID := decodeResult(t, res.Text)["def_id"].(string)

	// get from tenant A → opaque not-found (no cross-tenant leak).
	res, _ = tool.Execute(ctxA, json.RawMessage(`{"op":"get","def_id":"`+defID+`"}`))
	if !res.IsError {
		t.Errorf("tenant A get of tenant B's def succeeded; want refusal. body=%s", res.Text)
	}
	if !strings.Contains(res.Text, "not found") {
		t.Errorf("cross-tenant get should return opaque not-found; got %s", res.Text)
	}

	// list-by-name from tenant A → must NOT include B's version.
	res, _ = tool.Execute(ctxA, json.RawMessage(`{"op":"list","name":"b-only"}`))
	if res.IsError {
		t.Fatalf("list-by-name under A: %s", res.Text)
	}
	if n := len(decodeResult(t, res.Text)["versions"].([]any)); n != 0 {
		t.Errorf("tenant A list-by-name of B's name returned %d versions; want 0 (tenant filter)", n)
	}

	// list-names (no name) from tenant A → must NOT enumerate B's name.
	res, _ = tool.Execute(ctxA, json.RawMessage(`{"op":"list"}`))
	if res.IsError {
		t.Fatalf("list-names under A: %s", res.Text)
	}
	if names, _ := decodeResult(t, res.Text)["names"].([]any); len(names) != 0 {
		t.Errorf("tenant A list-names leaked %d entries owned by B; want 0", len(names))
	}

	// promote from tenant A → refused (don't repoint/evict B's server).
	res, _ = tool.Execute(ctxA, json.RawMessage(`{"op":"promote","def_id":"`+defID+`"}`))
	if !res.IsError {
		t.Errorf("tenant A promote of tenant B's def succeeded; want refusal. body=%s", res.Text)
	}

	// retire from tenant A → refused; B's row must stay un-retired.
	res, _ = tool.Execute(ctxA, json.RawMessage(`{"op":"retire","def_id":"`+defID+`","retired":true}`))
	if !res.IsError {
		t.Errorf("tenant A retire of tenant B's def succeeded; want refusal. body=%s", res.Text)
	}
	// Confirm B still sees its row un-retired (the retire didn't leak through).
	res, _ = tool.Execute(ctxB, json.RawMessage(`{"op":"get","def_id":"`+defID+`"}`))
	if res.IsError {
		t.Fatalf("tenant B get of its own def: %s", res.Text)
	}
	if decodeResult(t, res.Text)["retired"].(bool) {
		t.Error("tenant A's cross-tenant retire mutated tenant B's row")
	}

	// Sanity: tenant B CAN get + list its own def (the guard isn't over-broad).
	res, _ = tool.Execute(ctxB, json.RawMessage(`{"op":"list","name":"b-only"}`))
	if res.IsError {
		t.Fatalf("tenant B list of its own name: %s", res.Text)
	}
	if n := len(decodeResult(t, res.Text)["versions"].([]any)); n != 1 {
		t.Errorf("tenant B list returned %d versions; want 1", n)
	}
}

// TestMCPServerDefTool_ForkFallsBackToSharedBase mirrors the AgentDef fix: a
// by-name fork by a per-tenant principal falls back to the SHARED ("") base
// when the name has no own-tenant version, so an MCP server seeded under the
// legacy "" tenant can be migrated without an explicit parent_def_id.
func TestMCPServerDefTool_ForkFallsBackToSharedBase(t *testing.T) {
	tool, baseCtx, cleanup := mcpServerDefFixture(t)
	defer cleanup()

	ctxShared := tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{AgentID: "a_test", TenantID: ""})
	res, _ := tool.Execute(ctxShared, json.RawMessage(`{"op":"create","name":"jobs","overlay":{"transport":"http","url":"http://localhost:3000/api/mcp"}}`))
	if res.IsError {
		t.Fatalf("create shared mcp server: %s", res.Text)
	}

	ctxT := tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "jobember"})
	res, _ = tool.Execute(ctxT, json.RawMessage(`{"op":"fork","name":"jobs"}`))
	if res.IsError {
		t.Fatalf(`by-name fork of the shared "" MCP server as tenant should succeed; got %s`, res.Text)
	}
}
