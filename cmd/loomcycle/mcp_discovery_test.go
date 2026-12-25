package main

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp/mcptest"
)

// Only a server that cannot tell one caller from another lists its tools on
// the connection calls use.
func TestMCPShares_OnlyServersNotToldWhoCalls(t *testing.T) {
	t.Setenv("LOOMCYCLE_TEST_TEMPLATED", "Bearer ${run.user_bearer}")
	cfg := &config.Config{MCPServers: map[string]config.MCPServer{
		"stdio":  {Transport: "stdio", Command: "x"},
		"plain":  {Transport: "http", URL: "http://a.example", Headers: map[string]string{"X-Env": "prod"}},
		"bearer": {Transport: "http", URL: "http://a.example", Headers: map[string]string{"Authorization": "Bearer ${run.user_bearer}"}},
		"user":   {Transport: "http", URL: "http://a.example", Headers: map[string]string{"X-User": "${run.user_id}"}},
		"run":    {Transport: "http", URL: "http://a.example", Headers: map[string]string{"X-Run": "${run.run_id}"}},
	}}
	reg := mcp.NewDynamicRegistry()
	for name, header := range map[string]string{"stored": "$cred:a", "env": "${LOOMCYCLE_TEST_TEMPLATED}"} {
		reg.Set(mcp.DynamicMCPServerSpec{TenantID: "acme", Name: name, Transport: "http", URL: "http://a.example", Headers: map[string]string{"Authorization": header}})
	}
	shares := mcpShares(cfg, mcpLookupView{reg})
	for name, want := range map[string]bool{"stdio": true, "plain": true, "bearer": false, "user": false, "run": true, "stored": false, "env": false, "unknown": false} {
		if got := shares("acme", name); got != want {
			t.Errorf("shares(%s) = %v, want %v", name, got, want)
		}
	}
}

// A definition's discovery setting reaches the client the pool builds, from
// yaml and from a runtime definition; a tool call still sends the credential.
func TestMCPPoolBuild_AppliesTheServersDiscovery(t *testing.T) {
	up := mcptest.NewServer(t)
	headers := map[string]string{"Authorization": "Bearer $cred:a"}
	cfg := &config.Config{
		Env:        config.Env{MCPAllowPrivateIPs: true},
		MCPServers: map[string]config.MCPServer{"static": {Transport: "http", URL: up.URL, Headers: headers, Discovery: "anonymous"}},
	}
	reg := mcp.NewDynamicRegistry()
	reg.Set(mcp.DynamicMCPServerSpec{TenantID: "acme", Name: "dynamic", Transport: "http", URL: up.URL, Headers: headers, Discovery: "anonymous", OperatorAuthored: true})
	reg.Set(mcp.DynamicMCPServerSpec{TenantID: "acme", Name: "default", Transport: "http", URL: up.URL, Headers: headers, OperatorAuthored: true})
	substitute := func(_ context.Context, s, _ string) (string, []string, error) {
		return strings.ReplaceAll(s, "$cred:a", "t"), nil, nil
	}
	build := mcpPoolBuild(cfg, mcpLookupView{reg}, &substitute, (&warnLog{}).logger())
	run := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "acme"})
	for name, want := range map[string]string{"static": "", "dynamic": "", "default": "Bearer t"} {
		c, err := build("acme", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Call(tools.WithMCPDiscovery(run), "initialize", map[string]any{}); err != nil {
			t.Fatal(err)
		}
		if got, _ := up.AuthorizationSeen("initialize"); got != want {
			t.Errorf("%s: discovery carried %q, want %q", name, got, want)
		}
		if _, err := c.Call(run, "tools/list", map[string]any{}); err != nil {
			t.Fatal(err)
		}
		if got, _ := up.AuthorizationSeen("tools/list"); got != "Bearer t" {
			t.Errorf("%s: a run's request carried %q, want the credential", name, got)
		}
	}
}
