package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// privateAllowlist is LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST for these tests:
// an exact name, a suffix-style entry and a range.
var privateAllowlist = []string{"forge-mcp", "internal", "10.20.0.0/16"}

// policyEngine is a credential engine built the way boot builds it, from the
// config's private-host allowlist.
func policyEngine(t *testing.T, allowlist []string, cidrOnly bool) *credential.Engine {
	t.Helper()
	return credential.NewEngine(policyEngineStore(t), mustSealer(t), credential.WithCleartextPolicy(credential.CleartextPolicy{Allowlist: allowlist, CIDROnly: cidrOnly}))
}

// RFC IG: a tenant operator's credential create takes an http allowed_urls
// entry only for a host the operator's private-host allowlist names exactly
// (or an IP literal in a listed range), and a refusal names the host.
func TestCredentialDefCreate_HTTPEntryNeedsAnExactlyListedPrivateHost(t *testing.T) {
	cases := []struct {
		name     string
		cidrOnly bool
		url      string
		want     string // "" = accepted
	}{
		{name: "listed exact name", url: "http://forge-mcp:80/mcp"},
		{name: "unlisted name", url: "http://other-mcp/mcp", want: `"other-mcp" is not on it`},
		{name: "suffix entry does not qualify", url: "http://git.internal/x", want: `"git.internal" is not on it`},
		{name: "cidr_only, IP literal in range", cidrOnly: true, url: "http://10.20.0.7/mcp"},
		{name: "cidr_only, listed name", cidrOnly: true, url: "http://forge-mcp/mcp", want: `"forge-mcp" is a host name`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tool, ctx := credFixture(t, "u1", testKEK())
			tool.Engine = policyEngine(t, privateAllowlist, c.cidrOnly)
			out, res := credExec(t, tool, ctx, `{"op":"create","scope":"tenant","name":"forge","value":"tok","allowed_urls":["`+c.url+`"]}`)
			if c.want == "" {
				if res.IsError {
					t.Fatalf("create refused: %s", res.Text)
				}
				if l, _ := out["allowed_urls"].([]any); len(l) != 1 || strings.Contains(l[0].(string), ":80") {
					t.Errorf("stored allowed_urls = %v, want one canonical entry without the default port", out["allowed_urls"])
				}
				return
			}
			if !res.IsError || !strings.Contains(res.Text, c.want) || !strings.Contains(res.Text, "LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST") {
				t.Fatalf("create = %s, want a refusal naming the allowlist and containing %q", res.Text, c.want)
			}
		})
	}
}

// The operator's placement for a user takes the same rule.
func TestCredentialPlace_HTTPEntryNeedsAnExactlyListedPrivateHost(t *testing.T) {
	f := newPlacedFixture(t)
	f.tool.Engine = credential.NewEngine(f.st, mustSealer(t), credential.WithCleartextPolicy(credential.CleartextPolicy{Allowlist: privateAllowlist}))
	place := func(url string) (map[string]any, string, bool) {
		out, res := credExec(t, f.tool, f.tenantOp(), `{"op":"create","scope":"user","scope_id":"ana","name":"forge","value":"tok-1","allowed_urls":["`+url+`"]}`)
		return out, res.Text, res.IsError
	}
	if _, text, isErr := place("http://forge-mcp/mcp"); isErr {
		t.Fatalf("placement for a listed host refused: %s", text)
	}
	if _, text, isErr := place("http://git.internal/mcp"); !isErr || !strings.Contains(text, `"git.internal" is not on it`) {
		t.Fatalf("placement for a suffix-matched host = %s, want it refused, naming the host", text)
	}
}

// A tenant operator may create an http MCP server whose $cred: header has a
// tenant credential covering the http URL; without a covering one it is
// refused, as for https.
func TestMCPServerDef_HTTPServerOnAPrivateHostTakesACoveringCredential(t *testing.T) {
	overlay := `{"transport":"http","url":"http://forge-mcp:8080/mcp","headers":{"Authorization":"Bearer $cred:tok"}}`
	setup := func(t *testing.T, covers string) *MCPServerDef {
		tool, done := mcpEnvRuleFixture(t)
		t.Cleanup(done)
		tool.Cfg.Env.HTTPPrivateHostAllowlist = privateAllowlist
		eng := credential.NewEngine(policyEngineStore(t), mustSealer(t), credential.WithCleartextPolicy(tool.Cfg.Env.CredentialCleartextPolicy()))
		list, err := eng.NormalizeAllowedURLs(&[]string{covers})
		if err != nil {
			t.Fatalf("placement of %s: %v", covers, err)
		}
		if _, err := eng.PutInline(context.Background(), credential.Identity{TenantID: "acme", Scope: "tenant", Name: "tok"}, "secret", nil, list, nil); err != nil {
			t.Fatal(err)
		}
		tool.Credentials = eng
		return tool
	}
	t.Run("covering", func(t *testing.T) {
		tool := setup(t, "http://forge-mcp:8080/mcp")
		if res := execDef(t, tool, mcpTenantOperatorCtx("acme"), `{"op":"create","name":"forge","overlay":`+overlay+`}`); res.IsError {
			t.Fatalf("create refused: %s", res.Text)
		}
	})
	t.Run("https entry does not cover http", func(t *testing.T) {
		tool := setup(t, "https://forge-mcp:8080/mcp")
		res := execDef(t, tool, mcpTenantOperatorCtx("acme"), `{"op":"create","name":"forge","overlay":`+overlay+`}`)
		if !res.IsError || !strings.Contains(res.Text, "do not cover") {
			t.Fatalf("create = %s, want it refused", res.Text)
		}
	})
}

func policyEngineStore(t *testing.T) teststore.Store {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func mustSealer(t *testing.T) *credential.Sealer {
	t.Helper()
	s, err := credential.NewSealer(testKEK(), "")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// An OAuth credential's create takes the same rule for an explicit
// allowed_urls: an http entry only for a qualifying host, refused naming it.
func TestCredentialDefOAuthCreate_HTTPEntryNeedsAnExactlyListedPrivateHost(t *testing.T) {
	body := func(name, url string) string {
		return `{"op":"create","usage":"oauth","scope":"tenant","name":"` + name + `","oauth":{"resource":"https://forge.example/mcp"},"allowed_urls":["https://forge.example/mcp","` + url + `"]}`
	}
	tool, ctx := credFixture(t, "u1", testKEK())
	tool.Engine = policyEngine(t, privateAllowlist, false)
	if _, res := credExec(t, tool, ctx, body("listed", "http://forge-mcp/mcp")); res.IsError {
		t.Fatalf("OAuth create for a listed host refused: %s", res.Text)
	}
	_, res := credExec(t, tool, ctx, body("suffix", "http://git.internal/mcp"))
	if !res.IsError || !strings.Contains(res.Text, `"git.internal" is not on it`) {
		t.Fatalf("OAuth create for a suffix-matched host = %s, want it refused, naming the host", res.Text)
	}
}
