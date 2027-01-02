package config

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// authConfig is a config with the given auth block, decoded as a file's is.
func authConfig(t *testing.T, auth string) *Config {
	t.Helper()
	c := &Config{}
	if err := yaml.Unmarshal([]byte(auth), &c.Auth); err != nil {
		t.Fatal(err)
	}
	return c
}

const pasteGate = "gates: { paste: { kind: token, label: Paste } }"

func TestResolveAuth_DefaultsToTokenModeWithImplicitTokenGate(t *testing.T) {
	p := mustResolve(t, &Config{})
	if p.ModeName() != AuthModeToken || p.SessionIdle() != 8*time.Hour || p.SessionAbsolute() != 168*time.Hour || p.ReauthWindow != 15*time.Minute {
		t.Errorf("policy = %+v", p)
	}
	if g, ok := p.TokenGate(); !ok || g.Name != "token" || g.Kind != AuthGateKindToken {
		t.Errorf("token mode must offer the implicit token gate; got %+v, %v", g, ok)
	}
	if g, err := resolveGuests(AuthGuestsConfig{}); err != nil || g.Enabled() || g.Allows("") {
		t.Errorf("guests = %+v, %v; want off", g, err)
	}

	var zero AuthPolicy // a Config built without validate
	if zero.Strict() || zero.ModeName() != AuthModeToken || zero.SessionIdle() != DefaultSessionIdle {
		t.Errorf("zero policy = %+v", zero)
	}
	if _, ok := zero.TokenGate(); !ok {
		t.Error("zero policy must offer the token gate")
	}
}

func TestResolveAuth_AListedGateReplacesTheImplicitOne(t *testing.T) {
	p := mustResolve(t, authConfig(t, "{ mode: strict, "+pasteGate+" }"))
	if g := p.LoginGates(); len(g) != 1 || g[0] != (AuthGate{Name: "paste", Kind: "token", Label: "Paste"}) {
		t.Errorf("strict gates = %+v, want only the listed paste gate", g)
	}
	p = mustResolve(t, authConfig(t, "{ "+pasteGate+" }"))
	if p.Strict() {
		t.Error("listing a gate turned strict mode on (decision 1)")
	}
	if g, _ := p.TokenGate(); g.Name != "paste" {
		t.Errorf("token gate = %+v, want the listed one", g)
	}
}

// Each row is an auth block that loads without the one value named.
func TestResolveAuth_Refuses(t *testing.T) {
	const everyAddress = "trusts every address"
	for _, tc := range []struct{ auth, want string }{
		{"session: { idle: soon }", "auth.session.idle: time: invalid duration"},
		{"session: { absolute: -1h }", "must be positive"},
		{"session: { idle: 48h, absolute: 24h }", "is longer than absolute"},
		{"session: { reauth_window: 0s }", "reauth_window: must be positive"},

		{"guests: { sources: [''] }", "invalid tenant id"},
		{"guests: { sources: ['a:b'] }", "invalid tenant id"},
		{"guests: { sources: [a/b] }", "invalid tenant id"},
		{"guests: { sources: [pool], max_ttl: soon }", "is not a duration"},
		{"guests: { sources: [pool], max_ttl: -1h }", "must be between 0 and"},

		// In token mode gate_only would protect nothing.
		{pasteGate + ", mode: token, strict: { user_tokens: gate_only }", "only in auth.mode: strict"},
		{pasteGate + ", mode: strict, strict: { user_tokens: sometimes }", "want any or gate_only"},

		// A policy that names no gate, an unknown gate, or the shared tenant
		// would lock people out or read as a restriction nothing applies.
		{pasteGate + ", tenant_policies: { acme: { gates: [] } }", "tenant_policies"},
		{pasteGate + ", tenant_policies: { acme: { gates: [google] } }", "tenant_policies"},
		{pasteGate + ", tenant_policies: { '': { gates: [paste] } }", "tenant_policies"},
		{pasteGate + ", tenant_policies: { ' acme': { gates: [paste] } }", "tenant_policies"},
		// Nor can it name a gate that signs nobody in.
		{"gates: { okta: { kind: scim } }, tenant_policies: { acme: { gates: [okta] } }", "tenant_policies"},

		// A proxy list that trusts every address lets any peer name its own
		// source address, which decides throttling, audit and ACL source_cidr
		// rules.
		{"trusted_proxies: [10.0.0.1, 0.0.0.0/0], client_ip_header: CF-Connecting-IP", everyAddress},
		{"trusted_proxies: ['::/0']", everyAddress},
		{"trusted_proxies: ['::ffff:0.0.0.0/96']", everyAddress},
		{"grpc_trusted_proxies: [0.0.0.0/0]", everyAddress},
		{"grpc_trusted_proxies: ['::/0']", everyAddress},
		{"trusted_proxies: [not-a-network]", "is not a CIDR or an address"},
		{"grpc_trusted_proxies: [not-a-network]", "auth.grpc_trusted_proxies"},
		{"client_ip_header: CF-Connecting-IP", "set auth.trusted_proxies too"},
		{"trusted_proxies: [10.0.0.0/8], client_ip_header: 'X Bad: header'", "is not a header name"},
	} {
		t.Run(tc.auth, func(t *testing.T) {
			wantError(t, resolveAuth(authConfig(t, "{ "+tc.auth+" }")), tc.want)
		})
	}
}

// auth.grpc_trusted_proxies is its own list, empty by default and never
// filled from the HTTP one.
func TestResolveAuth_TrustedProxies(t *testing.T) {
	p := mustResolve(t, authConfig(t, "{ trusted_proxies: [172.18.0.0/16, 127.0.0.1], client_ip_header: cf-connecting-ip }"))
	if len(p.TrustedProxies) != 2 || p.TrustedProxies[1].Bits() != 32 || p.ClientIPHeader != "Cf-Connecting-Ip" {
		t.Errorf("resolved = %+v", p)
	}
	if len(p.GRPCTrustedProxies) != 0 {
		t.Errorf("the HTTP list reached the gRPC one: %v", p.GRPCTrustedProxies)
	}
	p = mustResolve(t, authConfig(t, "grpc_trusted_proxies: [10.0.0.0/16, 127.0.0.1]"))
	if g := p.GRPCTrustedProxies; len(g) != 2 || g[1].Bits() != 32 || len(p.TrustedProxies) != 0 {
		t.Errorf("gRPC list = %v, HTTP list = %v", g, p.TrustedProxies)
	}
}

// A set of entries that together cover a whole address family trusts every
// address as surely as one /0 does, so it is refused too, on every trusted
// proxy list, a v4-mapped entry counted as the IPv4 it is.
func TestResolveAuth_ATrustedProxySetCoveringEverythingIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, list, want string }{
		{"two ipv4 halves", "[0.0.0.0/1, 128.0.0.0/1]", "trusts every"},
		{"two ipv6 halves", "['::/1', '8000::/1']", "trusts every"},
		{"a v4-mapped half", "['::ffff:0.0.0.0/97', 128.0.0.0/1]", "trusts every"},
		{"overlapping ipv4 pieces", "[0.0.0.0/2, 0.0.0.0/1, 64.0.0.0/2, 128.0.0.0/2, 192.0.0.0/2]", "trusts every"},
		{"a set with a gap", "[0.0.0.0/1, 128.0.0.0/2, 10.0.0.1]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantRefusal(t, resolveAuth(authConfig(t, "trusted_proxies: "+tc.list)), tc.want)
			wantRefusal(t, resolveAuth(authConfig(t, "grpc_trusted_proxies: "+tc.list)), tc.want)
			_, err := resolveGate(t, "cf", "trusted_proxy_cidrs: "+tc.list)
			wantRefusal(t, err, tc.want)
		})
	}
}

// A list broader than a /16 (IPv4) or a /48 (IPv6) loads, with a warning: it
// is usually a private range typed for a single proxy address.
func TestResolveAuth_ABroadTrustedProxyRangeWarns(t *testing.T) {
	c := mustGateConfig(t, [3]string{"g", "cf", "trusted_proxy_cidrs: [10.0.0.0/8]"})
	c.Auth.TrustedProxies = []string{"10.0.0.0/8", "172.18.0.0/16"}
	c.Auth.GRPCTrustedProxies = []string{"2001:db8::/32"}
	mustResolve(t, c)
	if !warned(c, "auth.trusted_proxies", "10.0.0.0/8") || !warned(c, "auth.grpc_trusted_proxies", "2001:db8::/32") || !warned(c, "trusted_proxy_cidrs", "10.0.0.0/8") {
		t.Errorf("warnings = %q, want one for each list", c.Warnings)
	}
	if warned(c, "172.18.0.0/16") {
		t.Errorf("a /16 warned: %q", c.Warnings)
	}
}

func TestResolveAuth_Guests(t *testing.T) {
	g, err := resolveGuests(authConfig(t, "guests: { sources: [pool, pool, staff], max_ttl: 30d }").Auth.Guests)
	if err != nil || !reflect.DeepEqual(g.Sources, []string{"pool", "staff"}) || g.MaxTTL != 30*24*time.Hour || !g.Allows("staff") || g.Allows("acme") {
		t.Errorf("resolved = %+v, %v", g, err)
	}
	// The documented `max_ttl: 0` is a number in yaml.
	if g, err := resolveGuests(authConfig(t, "guests: { sources: [pool], max_ttl: 0 }").Auth.Guests); err != nil || g.MaxTTL != 0 {
		t.Errorf("max_ttl 0 = %+v, %v", g, err)
	}
}

func TestResolveAuth_StrictUserTokensGateOnly(t *testing.T) {
	for v, want := range map[string]bool{"''": false, UserTokensAny: false, UserTokensGateOnly: true} {
		p := mustResolve(t, authConfig(t, "{ mode: strict, "+pasteGate+", strict: { user_tokens: "+v+" } }"))
		if p.UserTokensGateOnly != want {
			t.Errorf("user_tokens %s: gate_only = %v", v, p.UserTokensGateOnly)
		}
	}
}

func TestResolveAuth_TenantPolicyIsSortedAndDeduplicated(t *testing.T) {
	c := mustGateConfig(t, [3]string{"local", "password", ""}, [3]string{"paste", "token", ""})
	c.Auth.TenantPolicies = map[string]AuthTenantPolicyConfig{"acme": {Gates: []string{"paste", "local", "paste"}}}
	p := mustResolve(t, c)
	if got, ok := p.TenantGates("acme"); !ok || !reflect.DeepEqual(got, []string{"local", "paste"}) {
		t.Errorf("acme = %v %v", got, ok)
	}
	if _, ok := p.TenantGates("beta"); ok {
		t.Error("a tenant with no policy reports one")
	}
}

// The effective mode is the stricter of auth.mode and LOOMCYCLE_AUTH_MODE:
// neither plane lowers the other, and no pair is refused for disagreeing. The
// plane that decided is named only when the two disagree, in the policy and
// in one advisory, so `validate`, `doctor` and a reload print it too. A value
// that is not a mode fails the load, whichever plane holds it.
func TestResolveAuth_ModeIsTheStricterOfYAMLAndEnv(t *testing.T) {
	const yamlPlane, envPlane = "auth.mode", "LOOMCYCLE_AUTH_MODE"
	for _, tc := range []struct {
		yaml, env string
		mode, by  string
		refused   string // the plane a refusal names
	}{
		{yaml: "", env: "", mode: "token"},
		{yaml: "token", env: "", mode: "token"},
		{yaml: "", env: "token", mode: "token"},
		{yaml: "TOKEN", env: "token", mode: "token"},
		{yaml: "strict", env: "", mode: "strict"},
		{yaml: "", env: "strict", mode: "strict"},
		{yaml: "strict", env: " Strict ", mode: "strict"},
		{yaml: "strict", env: "token", mode: "strict", by: yamlPlane},
		{yaml: " Strict ", env: "TOKEN", mode: "strict", by: yamlPlane},
		{yaml: "token", env: "strict", mode: "strict", by: envPlane},
		{yaml: "TOKEN", env: " Strict ", mode: "strict", by: envPlane},
		{yaml: "lax", env: "", refused: yamlPlane},
		{yaml: "open", env: "strict", refused: yamlPlane},
		{yaml: "", env: "open", refused: envPlane},
		{yaml: "strict", env: "lax", refused: envPlane},
	} {
		t.Run(tc.yaml+"/"+tc.env, func(t *testing.T) {
			c := authConfig(t, "{ mode: '"+tc.yaml+"', "+pasteGate+" }")
			c.Env.AuthMode = tc.env
			if tc.refused != "" {
				wantError(t, resolveAuth(c), tc.refused)
				return
			}
			mustResolve(t, c)
			p := mustResolve(t, c) // resolved again: still said once
			if p.ModeName() != tc.mode || p.ModeDecidedBy != tc.by {
				t.Errorf("mode %s decided by %q, want %s by %q", p.ModeName(), p.ModeDecidedBy, tc.mode, tc.by)
			}
			if tc.by == "" && len(c.Warnings) != 0 || tc.by != "" && (len(c.Warnings) != 1 || !warned(c, yamlPlane, envPlane, "strict", "token", "decided by "+tc.by)) {
				t.Errorf("warnings = %q", c.Warnings)
			}
		})
	}
}

// Strict mode with no gate would lock everybody out, whichever plane asked
// for it, and the refusal names that plane: blaming `auth.mode: strict` in
// front of a yaml that says token sends the operator to the wrong file.
func TestResolveAuth_StrictWithNoGateNamesThePlaneThatAskedForIt(t *testing.T) {
	for _, tc := range []struct {
		yaml, env string
		plane     string
		want, not string
	}{
		{"strict", "", "auth.mode", "auth.mode: strict needs", "LOOMCYCLE_AUTH_MODE"},
		{"strict", "token", "auth.mode", "auth.mode: strict needs", "LOOMCYCLE_AUTH_MODE"},
		{"strict", "strict", "auth.mode", "auth.mode: strict needs", "LOOMCYCLE_AUTH_MODE"},
		{"token", "strict", "LOOMCYCLE_AUTH_MODE", "strict mode (from LOOMCYCLE_AUTH_MODE) needs", "auth.mode: strict"},
		{"", "strict", "LOOMCYCLE_AUTH_MODE", "strict mode (from LOOMCYCLE_AUTH_MODE) needs", "auth.mode: strict"},
	} {
		c := &Config{Env: Env{AuthMode: tc.env}, Auth: AuthConfig{Mode: tc.yaml}}
		err := resolveAuth(c)
		wantError(t, err, "interactive gate", tc.want)
		if strings.Contains(err.Error(), tc.not) {
			t.Errorf("yaml=%q env=%q: err = %v, want it not to say %q", tc.yaml, tc.env, err, tc.not)
		}
		// The same plane is named where strict mode is the reason the audit
		// stream is required.
		c.ResolvedAuth = AuthPolicy{Mode: AuthModeStrict, ModeSource: tc.plane}
		if got := c.AuditRequiredReason(0); got != tc.plane+" is strict" {
			t.Errorf("yaml=%q env=%q: audit reason = %q", tc.yaml, tc.env, got)
		}
	}
}

func TestLoad_ResolvesTheAuthBlock(t *testing.T) {
	refuseYAML(t, "auth: { mode: strict }\n", "interactive gate")
	// Strict mode turns the signed audit stream on, which needs the key.
	t.Setenv("LOOMCYCLE_SECRET_KEY", "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	p := mustLoadYAML(t, "auth: { mode: strict, session: { idle: 1h }, "+pasteGate+" }\n").ResolvedAuth
	if !p.Strict() || p.SessionIdle() != time.Hour {
		t.Errorf("resolved = %+v", p)
	}
}

func TestAuthModeLowered_OnlyStrictToTokenLowers(t *testing.T) {
	strict, token := AuthPolicy{Mode: AuthModeStrict}, AuthPolicy{Mode: AuthModeToken}
	if !AuthModeLowered(strict, token) || AuthModeLowered(token, strict) || AuthModeLowered(strict, strict) || AuthModeLowered(token, AuthPolicy{}) {
		t.Error("AuthModeLowered disagrees with strict > token")
	}
}

// auth.login_origins lists the origins the login page may take a bearer from
// over postMessage. None by default; entries are trimmed and lose a trailing
// slash, so they compare equal to what a browser reports as an origin.
func TestAuthLoginOrigins_YAMLList(t *testing.T) {
	if got := mustLoadYAML(t, "agents: {}\n").Auth.LoginOrigins; len(got) != 0 {
		t.Errorf("no block: login origins = %q, want none", got)
	}
	got := mustLoadYAML(t, `auth: { login_origins: [" https://landing.example/ ", "https://other.example"] }`).Auth.LoginOrigins
	if !reflect.DeepEqual(got, []string{"https://landing.example", "https://other.example"}) {
		t.Errorf("login origins = %q", got)
	}
	refuseYAML(t, `auth: { login_origins: ["https://landing.example", ""] }`, "auth.login_origins")

	// The variable is retired: reported when the yaml lists its origins,
	// refused when it does not.
	t.Setenv("LOOMCYCLE_UI_LOGIN_ORIGINS", "https://landing.example/")
	requireRetiredAdvisory(t, mustLoadYAML(t, `auth: { login_origins: ["https://landing.example"] }`), "LOOMCYCLE_UI_LOGIN_ORIGINS")
	refuseYAML(t, "agents: {}\n", "auth.login_origins")
}

// The retired variable was one comma-separated value; the yaml key is a list.
// An entry that still carries several origins (or a space) matches no origin
// a browser reports, so the receiver would be on and never accept: refused,
// with the key and what to write.
func TestAuthLoginOrigins_RefusesSeveralOriginsInOneEntry(t *testing.T) {
	for _, sep := range []string{",", ", ", " ", "\t"} {
		_, err := loadYAMLString(t, `auth: { login_origins: ["https://landing.example", "https://a.example`+sep+`https://b.example"] }`)
		wantError(t, err, "auth.login_origins", "entry 2", "one origin per list item")
		if strings.Contains(err.Error(), "b.example") {
			t.Errorf("%q: error carries the entry: %s", sep, err)
		}
	}
}

func TestAuthOAuth_ClientRequestsPer10m(t *testing.T) {
	for auth, want := range map[string]int{
		"{ mode: token }": DefaultOAuthClientRequestsPer10m,
		"{ oauth: { client_requests_per_10m: 0 } }":     DefaultOAuthClientRequestsPer10m,
		"{ oauth: { client_requests_per_10m: 20000 } }": 20000,
	} {
		if got := mustLoadYAML(t, yamlDefaults+"auth: "+auth).Auth.OAuth.RequestsPer10m(); got != want {
			t.Errorf("%s: %d, want %d", auth, got, want)
		}
	}
	refuseYAML(t, yamlDefaults+"auth: { oauth: { client_requests_per_10m: -1 } }", "auth.oauth.client_requests_per_10m")
}
