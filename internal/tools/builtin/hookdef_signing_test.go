package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
)

// A HookDef's signing_secret is a reference to a credential of the author's
// own tenant that a call to the hook's url can resolve. Anything else is
// refused when the definition is written, before a call could use it.
func TestHookDef_SigningSecretMustNameAnAuthorBoundCredential(t *testing.T) {
	signed := func(url, ref string) string {
		return `{"op":"create","name":"signed","overlay":{"event":"pre","body":{"kind":"http","url":"` + url + `","signing_secret":"` + ref + `"}}}`
	}
	const url = "https://hooks.example/gate"
	cases := []struct {
		name   string
		admin  bool
		tenant string
		input  string
		ok     bool
	}{
		{"own tenant credential", false, "acme", signed(url, "$cred:hook_sign"), true},
		{"literal secret", false, "acme", signed(url, "s3cr3t-literal"), false},
		{"literal secret, admin", true, "acme", signed(url, "s3cr3t-literal"), false},
		{"credential the tenant does not have", false, "acme", signed(url, "$cred:absent"), false},
		{"another tenant's credential", false, "acme", signed(url, "$cred:globex_sign"), false},
		{"author with no tenant", false, "", signed(url, "$cred:hook_sign"), false},
		{"restricted to the hook's url", false, "acme", signed(url, "$cred:scoped_sign"), true},
		{"restricted to other urls", false, "acme", signed(url, "$cred:elsewhere_sign"), false},
		{"admin names one created later", true, "acme", signed(url, "$cred:absent"), true},
		{"on a code body", true, "acme", `{"op":"create","name":"signed","overlay":{"event":"pre","body":{"kind":"code-js","code":"function hook(){}","signing_secret":"$cred:hook_sign"}}}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tool, s := hookDefFixture(t)
			tool.CompileCode = func(context.Context, string) error { return nil }
			tool.Credentials = peerCredsOver(t, s,
				tenantCred("acme", "hook_sign", "v1"),
				tenantCred("globex", "globex_sign", "v2"),
				storedCred{tenant: "acme", scope: "tenant", name: "scoped_sign", value: "v3", allowed: []string{"https://hooks.example"}},
				storedCred{tenant: "acme", scope: "tenant", name: "elsewhere_sign", value: "v4", allowed: []string{"https://other.example"}},
			)
			ctx := hookTenantCtx(c.tenant)
			if c.admin {
				ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: c.tenant, Subject: "op", Scopes: []string{auth.ScopeAdmin}})
			}
			_, text, isErr := runHookDef(t, tool, ctx, c.input)
			if isErr == c.ok {
				t.Fatalf("ok = %v, want %v: %s", !isErr, c.ok, text)
			}
			for _, v := range []string{"v1", "v2", "v3", "v4"} {
				if isErr && strings.Contains(text, `"`+v+`"`) {
					t.Fatalf("a credential value appears in the refusal: %s", text)
				}
			}
		})
	}
}

// A fork re-checks the merged definition: a signing secret whose credential is
// gone is refused even when the fork does not touch it.
func TestHookDef_ForkRechecksTheInheritedSigningSecret(t *testing.T) {
	tool, s := hookDefFixture(t)
	tool.Credentials = peerCredsOver(t, s, tenantCred("acme", "hook_sign", "v1"))
	ctx := hookTenantCtx("acme")
	mustHookDef(t, tool, ctx, `{"op":"create","name":"signed","overlay":{"event":"pre","body":{"kind":"http","url":"https://hooks.example/gate","signing_secret":"$cred:hook_sign"}}}`)

	tool.Credentials = peerCredsOver(t, s) // a different engine over the same store still has it
	mustHookDef(t, tool, ctx, `{"op":"fork","name":"signed","overlay":{"timeout_ms":900}}`)

	tool.Credentials = nil // no credential store: nothing can be checked, so a non-admin is refused
	if _, text, isErr := runHookDef(t, tool, ctx, `{"op":"fork","name":"signed","overlay":{"timeout_ms":1000}}`); !isErr {
		t.Fatalf("a fork kept a signing secret nobody could check: %s", text)
	}
}

// The stored definition keeps the reference, and its content hash covers it.
func TestHookDef_SigningSecretIsStoredAsTheReference(t *testing.T) {
	tool, s := hookDefFixture(t)
	tool.Credentials = peerCredsOver(t, s, tenantCred("acme", "hook_sign", "the-value"))
	ctx := hookTenantCtx("acme")
	mustHookDef(t, tool, ctx, `{"op":"create","name":"signed","overlay":{"event":"pre","body":{"kind":"http","url":"https://hooks.example/gate","signing_secret":"$cred:hook_sign"}}}`)
	row, err := s.HookDefGetActive(ctx, "acme", "signed")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(row.Definition), "the-value") {
		t.Fatalf("the credential's value was stored: %s", row.Definition)
	}
	var def hooks.Def
	if err := json.Unmarshal(row.Definition, &def); err != nil {
		t.Fatal(err)
	}
	if def.Body.SigningSecret != "$cred:hook_sign" || row.ContentSHA256 != hooks.SignDef("signed", def) {
		t.Fatalf("stored %+v, hash %s", def.Body, row.ContentSHA256)
	}
}

// A header credential is sent as it is, so whoever the author is, it must be
// restricted to URLs that cover the hook's own. An admin may still name one
// that is stored later; the call checks it.
func TestHookDef_HeaderCredentialMustBeRestrictedToTheHooksURL(t *testing.T) {
	create := func(value string) string {
		return `{"op":"create","name":"h","overlay":{"event":"pre","body":{"kind":"http","url":"https://hooks.example/gate","headers":{"Authorization":"` + value + `"}}}}`
	}
	for _, c := range []struct {
		name   string
		admin  bool
		tenant string
		value  string
		ok     bool
	}{
		{"no credential", false, "acme", "literal", true},
		{"restricted to the hook's url", false, "acme", "Bearer $cred:scoped", true},
		{"restricted to other urls", false, "acme", "Bearer $cred:elsewhere", false},
		{"not restricted", false, "acme", "Bearer $cred:open", false},
		{"a second one not restricted", false, "acme", "$cred:scoped $cred:open", false},
		{"one the tenant does not have", false, "acme", "$cred:absent", false},
		{"another tenant's", false, "acme", "$cred:globex", false},
		{"author with no tenant", false, "", "$cred:scoped", false},
		{"GitHub App, restricted to the hook's url", false, "acme", "Bearer $ghapp:scoped", true},
		{"GitHub App, restricted to other urls", false, "acme", "Bearer $ghapp:elsewhere", false},
		{"GitHub App, not restricted", false, "acme", "Bearer $ghapp:open", false},
		{"GitHub App, author with no tenant", false, "", "Bearer $ghapp:scoped", false},
		{"admin, not restricted", true, "acme", "$cred:open", false},
		{"admin, GitHub App, not restricted", true, "acme", "$ghapp:open", false},
		{"admin, restricted to other urls", true, "acme", "$cred:elsewhere", false},
		{"admin, restricted to the hook's url", true, "acme", "$cred:scoped", true},
		{"admin, created later", true, "acme", "$cred:absent", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			tool, s := hookDefFixture(t)
			tool.Credentials = peerCredsOver(t, s,
				tenantCred("acme", "open", "v1"),
				storedCred{tenant: "globex", scope: "tenant", name: "globex", value: "v2", allowed: []string{"https://hooks.example"}},
				storedCred{tenant: "acme", scope: "tenant", name: "scoped", value: "v3", allowed: []string{"https://hooks.example"}},
				storedCred{tenant: "acme", scope: "tenant", name: "elsewhere", value: "v4", allowed: []string{"https://other.example"}},
			)
			ctx := hookTenantCtx(c.tenant)
			if c.admin {
				ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: c.tenant, Subject: "op", Scopes: []string{auth.ScopeAdmin}})
			}
			if _, text, isErr := runHookDef(t, tool, ctx, create(c.value)); isErr == c.ok {
				t.Fatalf("ok = %v, want %v: %s", !isErr, c.ok, text)
			}
		})
	}

	// A fork is checked again: moving the url would otherwise send the
	// credential somewhere new.
	tool, s := hookDefFixture(t)
	tool.Credentials = peerCredsOver(t, s, storedCred{tenant: "acme", scope: "tenant", name: "scoped", value: "v", allowed: []string{"https://hooks.example"}})
	mustHookDef(t, tool, hookTenantCtx("acme"), create("$cred:scoped"))
	if _, text, isErr := runHookDef(t, tool, hookTenantCtx("acme"), `{"op":"fork","name":"h","overlay":{"body":{"kind":"http","url":"https://elsewhere.example","headers":{"Authorization":"$cred:scoped"}}}}`); !isErr {
		t.Fatalf("a fork moved the hook off the credential's urls: %s", text)
	}
}
