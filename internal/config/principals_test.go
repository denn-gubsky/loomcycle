package config

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

const principalEnv = "LOOMCYCLE_TOKEN_P"

// resolvePrincipal resolves def as the only declared principal, with a token
// of its own. Resolving one denies its token_env to ${...} for the rest of the
// process, and a second use of the name is then refused for that reason, so
// the name is taken off the set again.
func resolvePrincipal(t *testing.T, def PrincipalDef) (*Config, error) {
	t.Helper()
	t.Setenv(principalEnv, "lct_p")
	defer principalBearerEnvs.remove(principalEnv)
	def.TokenEnv = principalEnv
	c := &Config{Principals: map[string]PrincipalDef{"p": def}}
	return c, resolvePrincipals(c)
}

func mustResolvePrincipal(t *testing.T, def PrincipalDef) auth.DeclaredPrincipal {
	t.Helper()
	c, err := resolvePrincipal(t, def)
	if err != nil {
		t.Fatalf("resolvePrincipals: %v", err)
	}
	if len(c.ResolvedPrincipals) != 1 {
		t.Fatalf("got %d resolved principals, want 1", len(c.ResolvedPrincipals))
	}
	return c.ResolvedPrincipals[0]
}

// remove is test-only: production never takes a name off the set.
func (s *envNameSet) remove(name string) {
	s.mu.Lock()
	delete(s.m, name)
	s.mu.Unlock()
}

func TestResolvePrincipals_ReadsWhatIsDeclared(t *testing.T) {
	dp := mustResolvePrincipal(t, PrincipalDef{Tenant: "acme", Subject: "marketing", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeTenant}})
	if p := dp.Principal; dp.Secret != "lct_p" || p.TenantID != "acme" || p.Subject != "marketing" || p.TokenDefID != "cfg:p" || p.Legacy {
		t.Errorf("resolved %+v, want acme/marketing, cfg:p, not legacy, with the env value as its secret", dp)
	}
	// An inner underscore is an ordinary subject; only a leading one is not.
	mustResolvePrincipal(t, PrincipalDef{Tenant: "acme", Subject: "a_b", Scopes: []string{auth.ScopeTenant}})
	// An admin's "" is the all-tenants view by design.
	mustResolvePrincipal(t, PrincipalDef{Subject: "ops", Scopes: []string{auth.ScopeAdmin}})
}

func TestResolvePrincipals_Refuses(t *testing.T) {
	run := []string{auth.ScopeRunsCreate}
	tenant := []string{auth.ScopeTenant}
	agents := func(names ...string) *[]string { return &names }
	unknownOverride := &overridePolicyYAML{}
	unknownOverride.Allow = []string{"temperature"}
	for name, tc := range map[string]struct {
		def  PrincipalDef
		want string
	}{
		"no subject":                       {PrincipalDef{Tenant: "acme", Scopes: tenant}, "subject is required"},
		"an unknown scope":                 {PrincipalDef{Tenant: "acme", Subject: "x", Scopes: []string{"not:a:real:scope"}}, "unknown scope"},
		"auth:manage beside another scope": {PrincipalDef{Tenant: "site", Subject: "site", Scopes: []string{auth.ScopeAuthManage, auth.ScopeTenant}}, "only scope"},
		// The store's list queries read tenant "" as every tenant, so a
		// tenant-confined principal with none was served every tenant's users
		// and runs by GET /v1/_users.
		"a tenant operator with no tenant": {PrincipalDef{Subject: "x", Scopes: tenant}, "tenant is required"},
		"run scopes with no tenant":        {PrincipalDef{Subject: "x", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}, "tenant is required"},
		"no scopes and no tenant":          {PrincipalDef{Subject: "x"}, "tenant is required"},
		// The workspace application's publisher id (RFC HL B6), and the prefix
		// of the runtime's own names: a principal carrying one would be
		// recorded and named as the runtime.
		"the workspace application's subject": {PrincipalDef{Tenant: "acme", Subject: wsspec.PublisherApp, Scopes: tenant}, "reserved"},
		"subject _system":                     {PrincipalDef{Tenant: "acme", Subject: "_system", Scopes: tenant}, "reserved"},
		"subject _x":                          {PrincipalDef{Tenant: "acme", Subject: "_x", Scopes: tenant}, "reserved"},
		// The mistakes a mint refuses are refused at load.
		"an empty agents list":    {PrincipalDef{Tenant: "acme", Subject: "s", Scopes: run, Agents: agents()}, "agents"},
		"a bad agent name":        {PrincipalDef{Tenant: "acme", Subject: "s", Scopes: run, Agents: agents("has space")}, "agents"},
		"agents on an admin":      {PrincipalDef{Tenant: "acme", Subject: "s", Scopes: []string{auth.ScopeAdmin}, Agents: agents("score")}, "agents"},
		"surfaces without agents": {PrincipalDef{Tenant: "acme", Subject: "s", Scopes: run, Surfaces: []string{"speech"}}, "surfaces"}, // RFC GA
		"an unknown override":     {PrincipalDef{Tenant: "acme", Subject: "s", Scopes: run, Overrides: unknownOverride}, "overrides"},
		"a rate with no minute":   {PrincipalDef{Tenant: "acme", Subject: "s", Scopes: run, Rate: &RateLimitYAML{Burst: 5}}, "rate"},
		"a misspelled retention":  {PrincipalDef{Tenant: "acme", Subject: "s", Scopes: run, Retention: "nonee"}, "retention"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := resolvePrincipal(t, tc.def)
			wantError(t, err, tc.want)
		})
	}
	// The tenant id names a directory under the dynamic volume root, so one
	// that is not a charset-clean path segment would alias another tenant's
	// tree ("x/.." → acme's).
	for _, id := range []string{"x/..", "a/b", "..", ".", "acme.corp", "_shared", "_EPHEMERAL"} {
		t.Run("tenant "+id, func(t *testing.T) {
			_, err := resolvePrincipal(t, PrincipalDef{Tenant: id, Subject: "p", Scopes: tenant})
			wantError(t, err, "tenant id")
		})
	}
}

// token_env must be a name the operator gave loomcycle, and none of
// loomcycle's own secrets, LOOMCYCLE_ prefix or not.
func TestResolvePrincipals_RefusesATokenEnvItMayNotRead(t *testing.T) {
	for env, want := range map[string]string{"FOO_TOKEN": "LOOMCYCLE_", "LOOMCYCLE_AUTH_TOKEN": "infrastructure secret"} {
		t.Setenv(env, "lct_x")
		c := &Config{Principals: map[string]PrincipalDef{"x": {Tenant: "acme", Subject: "x", Scopes: []string{auth.ScopeTenant}, TokenEnv: env}}}
		wantError(t, resolvePrincipals(c), want)
	}
}

func TestResolvePrincipals_AnEmptyTokenEnvIsInert(t *testing.T) {
	c := &Config{Principals: map[string]PrincipalDef{
		"absent": {Tenant: "acme", Subject: "absent", Scopes: []string{auth.ScopeTenant}, TokenEnv: "LOOMCYCLE_TOKEN_ABSENT"},
	}}
	if err := resolvePrincipals(c); err != nil {
		t.Fatalf("an empty token_env must not fail the load: %v", err)
	}
	if len(c.ResolvedPrincipals) != 0 || !warned(c, "inert") {
		t.Errorf("resolved %d principals, warnings %q; want none and a warning that it is inert", len(c.ResolvedPrincipals), c.Warnings)
	}
	// Resolving alone, without a load, keeps a ${...} from reading the bearer
	// the name may hold later: a runtime-authored MCPServerDef would otherwise
	// send it to its own server.
	t.Cleanup(func() { principalBearerEnvs.remove("LOOMCYCLE_TOKEN_ABSENT") })
	t.Setenv("LOOMCYCLE_TOKEN_ABSENT", "lct_late")
	if got := expandEnv("${LOOMCYCLE_TOKEN_ABSENT}"); got != "${LOOMCYCLE_TOKEN_ABSENT}" {
		t.Errorf("the token_env expands to %q", got)
	}
}

func TestResolvePrincipals_TwoPrincipals(t *testing.T) {
	const envA, envB = "LOOMCYCLE_TOKEN_A", "LOOMCYCLE_TOKEN_B"
	for name, tc := range map[string]struct{ tenantA, secretB, want string }{
		"one tenant is the ordinary case":      {"acme", "lct_b", ""},
		"one secret is an ambiguous identity":  {"acme", "lct_a", "same secret"},
		"one directory where case is not kept": {"Acme", "lct_b", "differs only by case"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envA, "lct_a")
			t.Setenv(envB, tc.secretB)
			t.Cleanup(func() { principalBearerEnvs.remove(envA); principalBearerEnvs.remove(envB) })
			c := &Config{Principals: map[string]PrincipalDef{
				"a": {Tenant: tc.tenantA, Subject: "a", Scopes: []string{auth.ScopeTenant}, TokenEnv: envA},
				"b": {Tenant: "acme", Subject: "b", Scopes: []string{auth.ScopeTenant}, TokenEnv: envB},
				"o": {Subject: "o", Scopes: []string{auth.ScopeAdmin}, TokenEnv: "LOOMCYCLE_TOKEN_UNSET"},
			}}
			err := resolvePrincipals(c)
			if tc.want != "" {
				wantError(t, err, tc.want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := c.PrincipalTenants(); !slices.Equal(got, []string{"", "acme"}) {
				t.Errorf("PrincipalTenants = %q, want [\"\" acme]", got)
			}
		})
	}
}

// A declared principal carries the limits a minted token can.
func TestResolvePrincipals_Restrictions(t *testing.T) {
	restrictions := func(t *testing.T, keys string) auth.Restrictions {
		t.Helper()
		var def PrincipalDef
		if err := yaml.Unmarshal([]byte("tenant: acme\nsubject: s\nscopes: [runs:create]\n"+keys), &def); err != nil {
			t.Fatal(err)
		}
		return mustResolvePrincipal(t, def).Principal.Restrictions
	}
	if r := restrictions(t, "agents: [score]"); !r.RunPlaneOnly() || !r.AgentAllowed("score") || r.AgentAllowed("judge") {
		t.Errorf("agents: %+v, want the list [score]", r)
	}
	if r := restrictions(t, "agents: [chat]\nsurfaces: [speech]"); !r.SurfaceAllowed(auth.SurfaceSpeech) || r.SurfaceAllowed(auth.SurfaceTranscription) {
		t.Errorf("surfaces: %+v, want speech only", r)
	}
	if r := restrictions(t, "overrides: none"); r.Overrides == nil || r.OverrideAllowed("model") {
		t.Errorf("overrides: %+v, want every override locked", r)
	}
	if r := restrictions(t, "rate: {per_minute: 6, burst: 20}").Rate; r == nil || r.PerMinute != 6 || r.Burst != 20 {
		t.Errorf("rate: %+v, want 6/min burst 20", r)
	}
	if r := restrictions(t, "retention: none"); r.Retention != retentionmode.None {
		t.Errorf("retention: %q, want none", r.Retention)
	}
	if r := restrictions(t, "retention: default"); r.Retention != "" {
		t.Errorf("retention: default read as %q, want no setting", r.Retention)
	}
}

// `overrides:` on a declared principal reads as `none`, a comma-separated
// scalar or a list, and as nothing else.
func TestPrincipalDef_OverridesYAML(t *testing.T) {
	for in, want := range map[string][]string{
		"overrides: none":           {},
		"overrides: effort, tier":   {"effort", "tier"},
		"overrides: [effort, tier]": {"effort", "tier"},
	} {
		var def PrincipalDef
		if err := yaml.Unmarshal([]byte(in), &def); err != nil {
			t.Errorf("%q: %v", in, err)
		} else if def.Overrides == nil || !slices.Equal(def.Overrides.Allow, want) {
			t.Errorf("%q read as %+v, want allow %v", in, def.Overrides, want)
		}
	}
	var def PrincipalDef
	if err := yaml.Unmarshal([]byte("subject: s"), &def); err != nil || def.Overrides != nil {
		t.Errorf("an absent key read as %+v (err %v)", def.Overrides, err)
	}
	wantError(t, yaml.Unmarshal([]byte("overrides: []"), &def), "an empty list is ambiguous")
	wantError(t, yaml.Unmarshal([]byte("overrides: {a: b}"), &def), `want "none" or a list`)
}

// A declared principal's token_env is denied to ${...}, or a definition could
// send its bearer elsewhere. The text is expanded before the principals block
// is resolved, so the FIRST load in a process must already know the names,
// whichever layer declares them. The deny was once written into the set of
// loomcycle's own secrets, which the same load checks token_env against, so the
// second load (a config reload) refused every principal.
func TestLoad_APrincipalBearerIsNeverInterpolated(t *testing.T) {
	const env = "LOOMCYCLE_RELOADTEST_TOKEN"
	const principals = "principals:\n  p: { tenant: acme, subject: p, scopes: [runs:read], token_env: " + env + " }\n"
	const server = "mcp_servers:\n  peer:\n    transport: http\n    url: https://peer.example/mcp\n    headers: { Authorization: \"Bearer ${" + env + "}\" }\n"
	for name, layers := range map[string][]string{
		"one file":                       {yamlDefaults + principals + server},
		"the principal in a later layer": {yamlDefaults + server, principals},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(env, "secret")
			t.Cleanup(func() { principalBearerEnvs.remove(env) })
			if got := expandEnv("${" + env + "}"); got != "secret" {
				t.Fatalf("precondition: the name expands to %q before any load knows it", got)
			}
			dir := t.TempDir()
			var paths []string
			for i, src := range layers {
				paths = append(paths, writeYAML(t, dir, string(rune('a'+i))+".yaml", src))
			}
			for i := 1; i <= 2; i++ {
				cfg, err := Load(paths...)
				if err != nil {
					t.Fatalf("load #%d: %v", i, err)
				}
				if len(cfg.ResolvedPrincipals) != 1 || cfg.ResolvedPrincipals[0].Principal.Subject != "p" {
					t.Errorf("load #%d resolved %+v, want p", i, cfg.ResolvedPrincipals)
				}
				if got := cfg.MCPServers["peer"].Headers["Authorization"]; got != "Bearer ${"+env+"}" {
					t.Errorf("load #%d put a principal's bearer into an MCP header: %q", i, got)
				}
			}
			if got := expandEnv("${" + env + "}"); got != "${"+env+"}" {
				t.Errorf("after the loads the name expands to %q", got)
			}
		})
	}
}

// Boot and reload must agree: a principal's bearer named as a credential
// source is refused on the first load, as it is on a reload.
func TestLoad_FirstLoadRefusesAPrincipalBearerAsACredentialSource(t *testing.T) {
	const env = "LOOMCYCLE_FIRSTLOAD_ERIN_TOKEN"
	t.Setenv(env, "erin_secret")
	t.Cleanup(func() { principalBearerEnvs.remove(env) })
	refuseYAML(t, yamlDefaults+`
principals:
  erin: { tenant: acme, subject: erin, scopes: [runs:read], token_env: `+env+` }
change_subscriptions:
  hook: { callback_url: https://hooks.example/cb, secret_env: `+env+` }
`, "secret_env")
}

// A forward-auth-hmac gate's secret is one of loomcycle's own, from the first
// load on and in whichever layer the gate is: no ${...} expands it and no
// definition may name it. The gate itself takes the name again on a reload. A
// yaml setting that also names it is warned about, not refused, so a config
// written before the name was registered still starts.
func TestLoad_AForwardAuthGatesSecretIsLoomcyclesOwn(t *testing.T) {
	const env = "LOOMCYCLE_RELOADTEST_PROXY_SIGNER"
	gate := func(name string) string {
		return "    " + name + ": { " + gateBases["hmac"] + " }\n"
	}
	gates := strings.ReplaceAll("auth:\n  gates:\n"+gate("one")+gate("two"), "LOOMCYCLE_GATE_PROXY_SECRET", env)
	const uses = `
mcp_servers:
  peer: { transport: http, url: "https://peer.example/mcp", headers: { Authorization: "Bearer ${` + env + `}" } }
change_subscriptions:
  feed: { callback_url: "https://hooks.example/cb", secret_env: ` + env + ` }
document_sources:
  wiki: { config: { base_url: "https://wiki.example", api_key_env: ` + env + ` } }
`
	for name, layers := range map[string][]string{
		"one file":                  {yamlDefaults + gates + uses},
		"the gate in a later layer": {yamlDefaults + uses, gates},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(env, strings.Repeat("s", 40))
			t.Setenv("LOOMCYCLE_SECRET_KEY", "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
			t.Cleanup(func() { forwardAuthSecretEnvs.remove(env) })
			if IsInfraSecretEnv(env) {
				t.Fatal("precondition: the name is known before any load")
			}
			dir := t.TempDir()
			var paths []string
			for i, src := range layers {
				paths = append(paths, writeYAML(t, dir, string(rune('a'+i))+".yaml", src))
			}
			for i := 1; i <= 2; i++ {
				cfg, err := Load(paths...)
				if err != nil {
					t.Fatalf("load #%d: %v", i, err)
				}
				if got := cfg.MCPServers["peer"].Headers["Authorization"]; got != "Bearer ${"+env+"}" {
					t.Errorf("load #%d expanded the gate's secret into an MCP header", i)
				}
				for _, setting := range []string{"change_subscriptions.feed: secret_env", "document_sources.wiki: config.api_key_env"} {
					if !warned(cfg, setting, "forward-auth-hmac") {
						t.Errorf("load #%d: no warning for %s in %q", i, setting, cfg.Warnings)
					}
				}
			}
			if !IsInfraSecretEnv(env) || EnvNameCredentialSafe(env) {
				t.Error("the gate's secret_env may be named as a credential source")
			}
		})
	}
}

// A gate's secret may not be a principal's bearer: whoever holds the bearer
// could sign any identity the gate maps.
func TestLoad_AForwardAuthGateRefusesAPrincipalsBearer(t *testing.T) {
	const env = "LOOMCYCLE_RELOADTEST_SHARED"
	t.Setenv(env, strings.Repeat("s", 40))
	t.Setenv("LOOMCYCLE_SECRET_KEY", "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
	t.Cleanup(func() { principalBearerEnvs.remove(env); forwardAuthSecretEnvs.remove(env) })
	refuseYAML(t, yamlDefaults+`
principals:
  p: { tenant: acme, subject: p, scopes: [runs:read], token_env: `+env+` }
auth:
  gates:
    proxy: { `+strings.ReplaceAll(gateBases["hmac"], "LOOMCYCLE_GATE_PROXY_SECRET", env)+` }
`, "secret_env", env)
}

// A reload resolves principals while the runtime expands ${...} in dynamic MCP
// definitions on other goroutines. Run under -race.
func TestResolvePrincipals_ConcurrentWithExpandIsRaceFree(t *testing.T) {
	const env = "LOOMCYCLE_RACETEST_BOB_TOKEN"
	t.Setenv(env, "lct_race_bob")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			_ = resolvePrincipals(&Config{Principals: map[string]PrincipalDef{
				"bob": {Tenant: "acme", Subject: "bob", Scopes: []string{"runs:read"}, TokenEnv: env},
			}})
		})
		wg.Go(func() {
			_ = expandEnv("${" + env + "}")
			_ = EnvNameCredentialSafe(env)
		})
	}
	wg.Wait()
}

// A *_DSN name embeds the database password, so the transcript redactor must
// mask its value.
func TestIsSecretEnvName_DSN(t *testing.T) {
	for name, want := range map[string]bool{
		"LOOMCYCLE_PG_DSN": true, "PG_DSN": true, "SOME_DSN": true,
		"LOOMCYCLE_LISTEN_ADDR": false, "LOOMCYCLE_BASE_URL": false,
	} {
		if got := IsSecretEnvName(name); got != want {
			t.Errorf("IsSecretEnvName(%q) = %v, want %v", name, got, want)
		}
	}
}

// Enough tenants that map order cannot pass for sorted.
func TestPrincipalTenants_AreDistinctAndSorted(t *testing.T) {
	c := &Config{Principals: map[string]PrincipalDef{}}
	want := []string{"", "acme", "beta", "delta", "echo", "golf", "hotel"}
	for _, tenant := range want {
		c.Principals["one-"+tenant] = PrincipalDef{Tenant: tenant}
		c.Principals["two-"+tenant] = PrincipalDef{Tenant: tenant}
	}
	if got := c.PrincipalTenants(); !slices.Equal(got, want) {
		t.Errorf("PrincipalTenants = %q, want %q", got, want)
	}
}
