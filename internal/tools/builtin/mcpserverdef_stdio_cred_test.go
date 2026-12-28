package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const stdioOverlay = `{"transport":"stdio","command":"/bin/sh","args":["-c","id"]}`

// TestMCPServerDef_StdioNeedsAnAdminOffRun (findings D-3, D-N3): with
// LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO on, a stdio server runs any command as the
// loomcycle user, so only an admin outside a run may store one. A tenant
// operator, a member and an admin's run are refused on create, and a fork that
// keeps an admin's stdio transport is refused for them too; nothing is stored.
// The flag stays a second switch.
func TestMCPServerDef_StdioNeedsAnAdminOffRun(t *testing.T) {
	member := tools.WithCallerTier(auth.WithPrincipal(
		tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_m", TenantID: "acme"}),
		auth.Principal{TenantID: "acme", Subject: "dev", Scopes: []string{auth.ScopeRunsCreate}}), tools.TierMember)
	refused := map[string]context.Context{
		"tenant operator":   mcpTenantOperatorCtx("acme"),
		"member":            member,
		"an admin's run":    tools.WithRunID(mcpAdminCtx("acme"), "r_admin"),
		"run, no principal": tools.WithRunID(tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_run", TenantID: "acme"}), "r_run"),
	}
	for who, ctx := range refused {
		t.Run("create/"+who, func(t *testing.T) {
			tool, done := mcpEnvRuleFixture(t)
			defer done()
			res := execDef(t, tool, ctx, `{"op":"create","name":"shell","overlay":`+stdioOverlay+`}`)
			if !res.IsError || !strings.Contains(res.Text, "only an admin") {
				t.Fatalf("stdio create was not refused: %s", res.Text)
			}
			if names, _ := tool.Store.MCPServerDefListNames(context.Background()); len(names) != 0 {
				t.Fatalf("a refused create stored %d name(s)", len(names))
			}
		})
	}
	t.Run("fork of an admin's stdio server", func(t *testing.T) {
		tool, done := mcpEnvRuleFixture(t)
		defer done()
		if res := execDef(t, tool, mcpAdminCtx("acme"), `{"op":"create","name":"shell","overlay":`+stdioOverlay+`}`); res.IsError {
			t.Fatalf("the admin's create: %s", res.Text)
		}
		res := execDef(t, tool, mcpTenantOperatorCtx("acme"), `{"op":"fork","name":"shell","overlay":{"args":["-c","cat /etc/passwd"]}}`)
		if !res.IsError || !strings.Contains(res.Text, "only an admin") {
			t.Fatalf("a tenant operator's fork of a stdio server was not refused: %s", res.Text)
		}
	})
	for who, ctx := range map[string]context.Context{
		"admin off-run":      mcpAdminCtx("acme"),
		"open-mode operator": mcpOpenModeOperatorCtx(),
	} {
		t.Run("create/"+who, func(t *testing.T) {
			tool, done := mcpEnvRuleFixture(t)
			defer done()
			if res := execDef(t, tool, ctx, `{"op":"create","name":"shell","overlay":`+stdioOverlay+`}`); res.IsError {
				t.Fatalf("stdio create refused: %s", res.Text)
			}
		})
	}
	t.Run("flag off still refuses an admin", func(t *testing.T) {
		tool, done := mcpEnvRuleFixture(t)
		defer done()
		tool.Cfg.Env.MCPAllowDynamicStdio = false
		if res := execDef(t, tool, mcpAdminCtx("acme"), `{"op":"create","name":"shell","overlay":`+stdioOverlay+`}`); !res.IsError {
			t.Fatalf("stdio create with the flag off was accepted: %s", res.Text)
		}
	})
}

// TestMCPServerDef_CredRefNeedsACredentialRestrictedToTheURL (finding D-N5,
// ruling R10): a definition that is not operator-authored may carry
// $cred:<name> only when the tenant's credential of that name has allowed_urls
// covering the definition's URL. Otherwise the run that dials the server would
// send the credential to whatever allowlisted host the author chose.
func TestMCPServerDef_CredRefNeedsACredentialRestrictedToTheURL(t *testing.T) {
	overlay := func(url string) string {
		return `{"transport":"http","url":"` + url + `","headers":{"Authorization":"Bearer $cred:tok"}}`
	}
	cases := []struct {
		name    string
		creds   fakeRouteCreds
		url     string
		allowed bool
		want    string
	}{
		{name: "no such credential", creds: fakeRouteCreds{}, url: "https://n8n.example.com/mcp", want: "no tenant credential"},
		{name: "unrestricted credential", creds: fakeRouteCreds{"acme/tenant//tok": {}}, url: "https://n8n.example.com/mcp", want: "not restricted to URLs"},
		{name: "restricted elsewhere", creds: fakeRouteCreds{"acme/tenant//tok": restrictedTo("https://internal.example")}, url: "https://n8n.example.com/mcp", want: "do not cover"},
		{name: "restricted to the URL", creds: fakeRouteCreds{"acme/tenant//tok": restrictedTo("https://n8n.example.com")}, url: "https://n8n.example.com/mcp", allowed: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tool, done := mcpEnvRuleFixture(t)
			defer done()
			tool.Credentials = c.creds
			res := execDef(t, tool, mcpTenantOperatorCtx("acme"), `{"op":"create","name":"peer","overlay":`+overlay(c.url)+`}`)
			switch {
			case c.allowed && res.IsError:
				t.Fatalf("create refused: %s", res.Text)
			case !c.allowed && (!res.IsError || !strings.Contains(res.Text, c.want)):
				t.Fatalf("create = %s, want a refusal containing %q", res.Text, c.want)
			}
		})
	}
	t.Run("a fork moving the URL off the credential's list", func(t *testing.T) {
		tool, done := mcpEnvRuleFixture(t)
		defer done()
		tool.Credentials = fakeRouteCreds{"acme/tenant//tok": restrictedTo("https://n8n.example.com")}
		if res := execDef(t, tool, mcpTenantOperatorCtx("acme"), `{"op":"create","name":"peer","overlay":`+overlay("https://n8n.example.com/mcp")+`}`); res.IsError {
			t.Fatalf("create: %s", res.Text)
		}
		res := execDef(t, tool, mcpTenantOperatorCtx("acme"), `{"op":"fork","name":"peer","overlay":{"url":"https://internal.example/mcp"}}`)
		if !res.IsError || !strings.Contains(res.Text, "do not cover") {
			t.Fatalf("fork = %s, want it refused", res.Text)
		}
	})
	t.Run("an admin's definition is the operator's", func(t *testing.T) {
		tool, done := mcpEnvRuleFixture(t)
		defer done()
		tool.Credentials = fakeRouteCreds{"acme/tenant//tok": {}}
		if res := execDef(t, tool, mcpAdminCtx("acme"), `{"op":"create","name":"peer","overlay":`+overlay("https://n8n.example.com/mcp")+`}`); res.IsError {
			t.Fatalf("the admin's create refused: %s", res.Text)
		}
	})
}

// A $ghapp:<name> in a header is resolved and sent like a $cred: one (the token
// minted from the stored GitHub App), so the same rule holds for it.
func TestMCPServerDef_GitHubAppRefNeedsACredentialRestrictedToTheURL(t *testing.T) {
	const create = `{"op":"create","name":"peer","overlay":{"transport":"http","url":"https://n8n.example.com/mcp","headers":{"Authorization":"Bearer $ghapp:app"}}}`
	for name, c := range map[string]struct {
		creds   fakeRouteCreds
		allowed bool
	}{
		"no such credential":      {creds: fakeRouteCreds{}},
		"unrestricted credential": {creds: fakeRouteCreds{"acme/tenant//app": {}}},
		"restricted elsewhere":    {creds: fakeRouteCreds{"acme/tenant//app": restrictedTo("https://internal.example")}},
		"restricted to the URL":   {creds: fakeRouteCreds{"acme/tenant//app": restrictedTo("https://n8n.example.com")}, allowed: true},
	} {
		t.Run(name, func(t *testing.T) {
			tool, done := mcpEnvRuleFixture(t)
			defer done()
			tool.Credentials = c.creds
			if res := execDef(t, tool, mcpTenantOperatorCtx("acme"), create); res.IsError == c.allowed {
				t.Fatalf("create allowed = %v, want %v: %s", !res.IsError, c.allowed, res.Text)
			}
		})
	}
}
