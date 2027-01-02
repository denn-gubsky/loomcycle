package config

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const gateSecretEnv = "LOOMCYCLE_TEST_GATE_SECRET"

var gateSecret = strings.Repeat("k", 40)

// gateBases are gates that load, one per kind and preset a test starts from.
var gateBases = map[string]string{
	"token":       "kind: token",
	"password":    "kind: password",
	"passkey":     "kind: passkey",
	"device":      "kind: device",
	"scim":        "kind: scim",
	"cf":          "kind: header, preset: cloudflare-access, team_domain: acme.cloudflareaccess.com, audience: aud-tag, trusted_proxy_cidrs: [172.18.0.0/16], identity_map: { tenant: acme }",
	"alb":         "kind: header, preset: aws-alb, alb_arn: 'arn:aws:elasticloadbalancing:eu-west-1:123456789012:loadbalancer/app/my-alb/50dc6c495c0c9188', trusted_proxy_cidrs: [10.0.0.0/16], identity_map: { tenant: acme }",
	"hmac":        "kind: header, preset: forward-auth-hmac, secret_env: LOOMCYCLE_GATE_PROXY_SECRET, trusted_proxy_cidrs: [127.0.0.1], identity_map: { tenant: acme }",
	"awsiam":      "kind: awsiam, server_id: lc.acme.internal, allowed_arns: ['arn:aws:iam::123456789012:role/ci-*'], identity_map: { tenant: acme, provision: auto }",
	"oidc":        "kind: oidc, preset: generic, issuer: 'https://idp.example', client_id: cid, client_secret_env: " + gateSecretEnv + ", identity_map: { tenant: acme }",
	"google":      googleNoMap + ", identity_map: { tenant: acme }",
	"google-bare": googleNoMap, // no identity_map
	"entra":       "kind: oidc, preset: entra, allowed_tids: [" + entraTID1 + "], client_id: cid, client_secret_env: " + gateSecretEnv + ", identity_map: { tenant: acme }",
	"oauth":       "kind: oauth, preset: github, allow_any_account: true, client_id: cid, client_secret_env: " + gateSecretEnv + ", identity_map: { tenant: acme }",
	"external":    externalUncapped + ", issued_token: unrestricted",
	// An external gate that leaves out the ceiling of the tokens it issues.
	"uncapped": externalUncapped,
}

const (
	externalUncapped = "kind: external, public_key: { kty: OKP, crv: Ed25519, x: 11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo }, identity_map: { tenant: acme }"

	googleNoMap = "kind: oidc, preset: google, allow_any_account: true, client_id: cid, client_secret_env: " + gateSecretEnv

	entraTID1 = "11111111-1111-1111-1111-111111111111"
	entraTID2 = "22222222-2222-2222-2222-222222222222"
)

// gateConfig is a config whose auth.gates are the given bases by name, each
// with the yaml keys of its change laid over it. The error is the decode's.
func gateConfig(t *testing.T, gates ...[3]string) (*Config, error) {
	t.Helper()
	t.Setenv(gateSecretEnv, gateSecret)
	c := &Config{Auth: AuthConfig{Gates: map[string]AuthGateConfig{}}}
	c.Env.SecretKey = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="
	c.Env.PublicURL = "https://lc.example"
	for _, spec := range gates {
		name, base, change := spec[0], spec[1], spec[2]
		if gateBases[base] == "" {
			t.Fatalf("no gate base %q", base)
		}
		var g AuthGateConfig
		for _, src := range []string{gateBases[base], change} {
			if err := yaml.Unmarshal([]byte("{ "+src+" }"), &g); err != nil {
				return nil, err
			}
		}
		c.Auth.Gates[name] = g
	}
	return c, nil
}

// changeGate lays the yaml keys of change over one gate of c.
func changeGate(t *testing.T, c *Config, name, change string) {
	t.Helper()
	g := c.Auth.Gates[name]
	if err := yaml.Unmarshal([]byte("{ "+change+" }"), &g); err != nil {
		t.Fatal(err)
	}
	c.Auth.Gates[name] = g
}

func mustGateConfig(t *testing.T, gates ...[3]string) *Config {
	t.Helper()
	c, err := gateConfig(t, gates...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// mustResolve resolves a config's auth block.
func mustResolve(t *testing.T, c *Config) AuthPolicy {
	t.Helper()
	if err := resolveAuth(c); err != nil {
		t.Fatal(err)
	}
	return c.ResolvedAuth
}

// resolveGate resolves base with change as the only gate, named g.
func resolveGate(t *testing.T, base, change string) (AuthGate, error) {
	t.Helper()
	c, err := gateConfig(t, [3]string{"g", base, change})
	if err == nil {
		err = resolveAuth(c)
	}
	if err != nil {
		return AuthGate{}, err
	}
	return c.ResolvedAuth.Gates[0], nil
}

func mustGate(t *testing.T, base, change string) AuthGate {
	t.Helper()
	g, err := resolveGate(t, base, change)
	if err != nil {
		t.Fatalf("%s with %q: %v", base, change, err)
	}
	return g
}

// Each row is a gate that loads with one change that must not: a value that
// cannot mean what it says, a key that would load without effect, or one that
// would let in more people than asked.
func TestResolveAuth_RefusesAGate(t *testing.T) {
	const (
		otherKind  = "only to kind"
		immutable  = "subject_claim_immutable"
		anyAccount = "allow_any_account"
	)
	for _, tc := range []struct{ base, change, want string }{
		{"token", "kind: magic", "unknown kind"},
		{"token", `kind: ""`, "kind is required"},

		// A key of another kind is a mistake to hear about, not to drop.
		{"token", "trusted: true", "only to kind: password"},
		{"token", "new_user: { status: pending }", "only to kind: password"},
		{"token", "manager_groups: [kb-editors]", "manager_groups"},
		{"token", "client_id: x", "only to kind: oidc"},
		{"token", "preset: cloudflare-access", "apply only to kind"},
		{"token", "allow_any_account: true", anyAccount},
		{"token", "allowed_arns: [x]", "apply only to kind: header"},
		{"token", "trusted_proxy_cidrs: [10.0.0.0/8]", "apply only to kind: header"},
		{"token", "max_sync_creates: 5", "max_sync_creates"},
		{"token", "callback_url: 'https://gate.example/'", "apply only to kind: external"},
		{"token", "hidden: true", "hidden applies only to"},
		{"token", "identity_map: { tenant: a }", "identity_map does not apply"},
		{"password", "identity_map: { tenant: a }", "identity_map does not apply"},
		{"password", "team_domain: a.b", "apply only to kind: header"},
		{"password", "allowed_orgs: [acme]", "only to kind: oauth"},
		{"password", "token_ttl: 1h", "only to kind: device"},
		{"passkey", "trusted: true", "takes only a label"},
		{"device", "identity_map: { tenant: acme }", "identity_map"},
		{"cf", "server_id: x", "apply only to kind: awsiam"},
		{"cf", "require_mfa: true", "do not apply to kind: header"},
		{"cf", "allowed_return_to: ['https://x']", "the password gate's keys"},
		{"cf", "discovery_url: 'https://x'", "apply only to kind: oidc"},
		{"awsiam", "trusted_proxy_cidrs: [10.0.0.0/8]", "apply only to kind: header"},
		{"awsiam", "scopes: [openid]", "apply only to kind: oidc"},
		{"awsiam", "preset: aws-alb", "apply only to kind: header"},
		{"oidc", "secret_env: LOOMCYCLE_X", "apply only to kind: header"},
		{"oidc", "trusted_proxy_cidrs: [10.0.0.0/8]", "apply only to kind: header"},
		{"oidc", "new_user: { access_mode: tenant }", "the password gate's keys"},
		{"oidc", "on_revoke: unlink", "on_revoke applies only to kind: external"},
		{"oidc", "identity_map: { legacy_subject_prefix: telegram- }", "legacy_subject_prefix"},
		{"oidc", "identity_map: { same_subject_as: teams }", "applies only to kind: external"},
		{"oauth", "issuer: 'https://x.example'", "kind: oidc"},
		{"scim", "callback_url: 'https://idp.example'", "authenticated by a scim:provision token"},
		{"scim", "require_mfa: false", "the password gate's keys"},
		{"external", "invites: { max_ttl: 1h }", "do not apply"},

		{"password", "invites: { default_ttl: 200h, max_ttl: 100h }", "must not exceed max_ttl (100h"},
		{"password", "invites: { max_ttl: 800h }", "max_ttl not 720h"},
		{"password", "resets: { ttl: 25h }", "at most 24h"},
		{"password", "allowed_return_to: ['http://site.example/']", "absolute https URL"},
		{"password", "allowed_return_to: [/welcome]", "absolute https URL"},
		{"password", "password: { lockout_minutes: -1 }", "lockout_minutes"},
		{"password", "password: { denylist_file: /nonexistent/denylist.txt }", "not a readable file"},
		{"password", "new_user: { access_mode: admin }", "want isolated or tenant"},
		{"password", "new_user: { access_mode: tenant }", "needs trusted: true"},
		{"password", "new_user: { status: disabled }", "new_user.status"},
		{"password", "manager_groups: [not a name]", "not a valid group name"}, // RFC HT P2, D4
		{"password", "manager_groups: [a,b,c,d,e,f,g,h,i,j,k,l,m,n,o,p,q]", "at most 16"},

		{"device", "rate: { per_minute: 0 }", "rate"},

		{"cf", "preset: nginx", "unknown preset"},
		{"cf", `preset: ""`, "preset is required"},
		{"cf", "trusted_proxy_cidrs: []", "trusted_proxy_cidrs is required"},
		{"cf", "trusted_proxy_cidrs: [0.0.0.0/0]", "trusts every address"},
		{"cf", "trusted_proxy_cidrs: [10.0.0.0/33]", "not a CIDR"},
		{"cf", "identity_map: null", "needs an identity_map"},
		{"cf", "identity_map: { new_user: { access_mode: tenant } }", "trusted"},
		{"cf", "team_domain: 'https://acme.cloudflareaccess.com'", "team_domain"},
		{"cf", `audience: ""`, "audience"},
		{"cf", "alb_arn: 'arn:aws:x'", "does not apply to preset cloudflare-access"},
		{"alb", `alb_arn: ""`, "alb_arn"},
		// A network load balancer signs no identity.
		{"alb", "alb_arn: 'arn:aws:elasticloadbalancing:eu-west-1:123456789012:loadbalancer/net/x/50dc6c495c0c9188'", "alb_arn"},
		{"alb", "team_domain: a.b", "does not apply to preset aws-alb"},
		{"hmac", `secret_env: ""`, "needs the shared secret"},
		{"hmac", "secret_env: HOME", "secret_env"},
		{"hmac", "secret_env: LOOMCYCLE_AUTH_TOKEN", "infrastructure secrets"},
		// A secret that verifies identities must be the operator's: a tenant
		// that can write its own credentials could otherwise set it and forge
		// an identity for anyone the gate maps into that tenant.
		{"hmac", `secret: "$cred:proxy"`, "operator"},
		{"hmac", `secret_env: "", secret: "$cred:proxy"`, "secret_env"},
		{"hmac", `secret_env: "", secret: hunter2-hunter2-hunter2-hunter2-hunter2`, "$cred:"},

		{"awsiam", "allowed_arns: []", "allowed_arns"},
		{"awsiam", "allowed_arns: ['arn:aws:iam::*:role/ci-*']", "literal 12-digit account"},
		{"awsiam", "allowed_arns: ['*']", "literal 12-digit account"},
		{"awsiam", "allowed_arns: ['arn:aws:sts::123456789012:assumed-role/ci/*']", "name the role"},
		{"awsiam", "sts_regions: [mars-1]", "not an AWS region"},
		{"awsiam", "identity_map: null", "needs an identity_map"},

		{"oidc", "client_id: ' '", "client_id: required"},
		{"oidc", "preset: ping", "unknown preset"},
		{"oidc", `issuer: ""`, "issuer: required"},
		{"oidc", "issuer: 'http://idp.example'", "must be https"},
		{"oidc", "allowed_domains: [acme.com]", "preset: google only"},
		{"oidc", "token_auth: jwt", "want basic or post"},
		{"oidc", "scopes: [a b]", "is not a scope"},
		{"oidc", "allowed_return_to: ['http://evil.example/']", "absolute https URL"},
		{"oidc", "identity_map: { groups: { claim: groups } }", "needs trusted: true"},
		{"oidc", "identity_map: null", "identity_map"}, // no implicit tenant
		{"oidc", "preset: cognito", "preset cognito wants"},
		{"oidc", "preset: okta, allowed_tids: [" + entraTID1 + "]", "preset: entra only"},
		{"oidc", "preset: okta, discovery_url: 'https://x.example/d'", "preset: generic only"},
		// RFC FA §8 credential at rest: the config takes no secret itself.
		{"oidc", `client_secret_env: "", client_secret: hunter2`, "client_secret"},
		{"oidc", `client_secret_env: "", client_secret: "$cred:google-oidc"`, "client_secret"},
		{"oidc", "client_secret_env: HOME", "LOOMCYCLE_*-prefixed"},
		{"oidc", "client_secret_env: LOOMCYCLE_TEST_UNSET_SECRET", "is empty or unset"},
		{"entra", "allowed_tids: []", "required for preset entra"},
		{"entra", "allowed_tids: [acme]", "not an Entra tenant id"},

		// allow_any_account opens the google preset to every Google account,
		// personal ones included (no hd claim), so a stranger's first sign-in
		// may make at most an account that waits for approval.
		{"google", "allow_any_account: false", "allowed_domains"},
		{"google", "allowed_domains: [acme.com]", "exclude each other"},
		{"google", "issuer: 'https://evil.example'", "preset google uses"},
		{"google", "identity_map: { provision: auto }", anyAccount},
		{"google", "identity_map: { provision: auto, new_user: { status: active } }", anyAccount},
		{"oidc", "allow_any_account: true", anyAccount},
		// Google reached through another preset would skip that rule.
		{"oidc", "issuer: 'https://accounts.google.com'", "preset: google"},
		{"oidc", "issuer: 'https://ACCOUNTS.google.com'", "preset: google"},
		{"oidc", `preset: "", issuer: "https://accounts.google.com"`, "preset: google"},
		{"oidc", "preset: okta, issuer: 'https://accounts.google.com'", "preset: google"},
		{"oidc", "preset: keycloak, issuer: 'https://accounts.google.com/'", "preset: google"},
		{"oidc", "discovery_url: 'https://accounts.google.com/.well-known/openid-configuration'", "preset: google"},

		{"oauth", `client_secret_env: "", client_secret: hunter2`, "literal"},
		{"oauth", "identity_map: null", "identity_map"},
		{"oauth", "preset: okta", "unknown preset"},
		{"oauth", "preset: gitea", "base_url"},
		{"oauth", "preset: gitlab, base_url: 'http://gitlab.example'", "https"},
		{"oauth", "preset: generic", "auth_url"},
		{"oauth", "require_org: true", "allowed_orgs"},
		{"oauth", "userinfo_url: 'https://s/u'", "preset generic"},
		{"oauth", "preset: generic, auth_url: 'https://s/a', token_url: 'https://s/t', userinfo_url: 'https://s/u', allowed_orgs: [x]", "claims.groups"},
		// On public github.com or gitlab.com anyone has an account, so a gate
		// there confines sign-in to allowed_orgs with require_org, or opts in
		// to open sign-in. A base_url naming the public instance is it too.
		{"oauth", "allow_any_account: false", anyAccount},
		{"oauth", "allow_any_account: false, allowed_orgs: [acme]", anyAccount},
		{"oauth", "allow_any_account: false, preset: gitlab", anyAccount},
		{"oauth", "allow_any_account: false, preset: gitlab, allowed_orgs: [acme]", anyAccount},
		{"oauth", "allow_any_account: false, base_url: 'https://github.com'", anyAccount},
		{"oauth", "allow_any_account: false, base_url: 'https://GitHub.com/'", anyAccount},
		{"oauth", "allow_any_account: false, base_url: 'https://www.github.com'", anyAccount},
		{"oauth", "allow_any_account: false, base_url: 'https://api.github.com'", anyAccount},
		{"oauth", "allow_any_account: false, base_url: 'https://github.com.:443'", anyAccount},
		{"oauth", "allow_any_account: false, preset: gitlab, base_url: 'https://GITLAB.com/'", anyAccount},
		{"oauth", "allow_any_account: false, preset: gitlab, base_url: 'https://www.gitlab.com'", anyAccount},
		// A provider's login, name and username are the user's to rename: an
		// identity map keyed on them would let a rename collide with someone
		// else's account or tenant. Only the immutable id may be the subject,
		// only a verified e-mail domain may pick the tenant, and groups come
		// only from the gate's own org-filtered list.
		{"oauth", "identity_map: { subject: login }", "identity_map.subject"},
		{"oauth", "identity_map: { subject: name }", "identity_map.subject"},
		{"oauth", "identity_map: { subject: username }", "identity_map.subject"},
		{"oauth", "identity_map: { subject: email, subject_claim_immutable: true }", "identity_map.subject"},
		{"oauth", "trusted: true, identity_map: { tenant: '', tenant_claim: login, allowed_tenants: { alice: acme } }", "identity_map.tenant_claim"},
		{"oauth", "trusted: true, identity_map: { groups: { claim: name } }", "identity_map.groups"},

		// A gate's subject names the account a sign-in reaches, so it must
		// come from a claim the provider never reassigns. Keyed on anything
		// else (an e-mail, a username) a person who gets the provider to put
		// another person's value in that claim signs in as them. Such a claim
		// loads only when the operator declares it immutable.
		{"oidc", "identity_map: { subject: email }", immutable},
		{"oidc", "preset: keycloak, identity_map: { subject: preferred_username }", immutable},
		{"oidc", "preset: auth0, identity_map: { subject: oid }", immutable},
		{"entra", "identity_map: { subject: upn }", immutable},
		{"cf", "identity_map: { subject: email }", immutable},
		{"external", "identity_map: { subject: email }", immutable},
		{"external", "identity_map: { subject: name }", immutable},
		{"awsiam", "identity_map: { subject: caller_arn }", immutable},
		{"awsiam", "identity_map: { subject: user_id }", immutable},
		// The declaration says nothing of the provider's own id.
		{"oidc", "identity_map: { subject_claim_immutable: true }", immutable},
		{"scim", "identity_map: { subject_claim_immutable: true }", immutable},

		{"scim", "identity_map: { tenant_claim: org, allowed_tenants: { a: a } }", "a SCIM gate's tenant is its token's"},
		{"scim", "identity_map: { subject: email }", "its subject is the SCIM id"},
		{"scim", "identity_map: { provision: known }", "a SCIM gate provisions (auto)"},
		{"scim", "identity_map: { groups: {} }", "needs trusted: true"},
		{"scim", "identity_map: { new_user: { access_mode: tenant } }", "needs trusted: true"},
		{"scim", "max_sync_removals: '0'", "must be a positive count"},
		{"scim", "max_sync_creates: -1", "must be positive"},

		{"external", "public_key: null", "required"},
		{"external", "public_key: { d: eA }", "private"},
		{"external", "public_key: null, hmac_secret: hunter2-hunter2-hunter2-hunter2-hunter2", "hmac_secret_env"},
		{"external", `public_key: null, hmac_secret: "$cred:gate-secret"`, "not accepted"}, // as for hmac above
		{"external", "hmac_secret_env: " + gateSecretEnv, "not both"},
		{"external", "public_key: null, hmac_secret_env: LOOMCYCLE_TEST_GATE_UNSET", "is empty"},
		{"external", "public_key: null, hmac_secret_env: HOME", "LOOMCYCLE_"},
		{"external", "identity_map: null", "identity_map"},
		{"external", "identity_map: { new_user: { access_mode: tenant } }", "trusted"},
		{"external", "callback_url: 'http://gate.example/login'", "https"},
		{"external", "allowed_return_to: ['https://app.example/']", "callback_url"},
		{"external", "on_removed: { reactivate: auto }", "not supported yet"},
		{"external", "on_revoke: forget", "on_revoke"},
		// A legacy prefix ("telegram-42") may not reach into a gate's
		// "<gate>:" namespace.
		{"external", "identity_map: { legacy_subject_prefix: telegram }", "legacy_subject_prefix"},
		{"external", "identity_map: { legacy_subject_prefix: 'tg:' }", "legacy_subject_prefix"},
		{"external", "identity_map: { legacy_subject_prefix: tele gram- }", "legacy_subject_prefix"},
		{"external", "identity_map: { legacy_subject_prefix: '-' }", "legacy_subject_prefix"},
		{"external", "identity_map: { legacy_subject_prefix: 'telegram:x-' }", "legacy_subject_prefix"},
	} {
		t.Run(tc.base+" "+tc.change, func(t *testing.T) {
			_, err := resolveGate(t, tc.base, tc.change)
			wantError(t, err, tc.want)
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("the refusal quotes the secret: %v", err)
			}
		})
	}
}

// What a gate cannot work without fails `loomcycle validate`, not the first
// invite or sign-in.
func TestResolveAuth_AGateNeedsItsEnvironment(t *testing.T) {
	for _, tc := range []struct{ base, change, publicURL, secretKey, want string }{
		{"password", "", "", "set", "LOOMCYCLE_PUBLIC_URL"},
		{"password", "", "https://lc.example", "", "LOOMCYCLE_SECRET_KEY"},
		{"device", "", "", "set", "LOOMCYCLE_PUBLIC_URL"},
		{"device", "", "https://lc.example", "", "LOOMCYCLE_SECRET_KEY"},
		{"oidc", "", "", "set", "LOOMCYCLE_PUBLIC_URL"},
		{"external", "", "", "set", "LOOMCYCLE_PUBLIC_URL"},
		{"awsiam", `server_id: ""`, "", "set", "server_id"},
		{"passkey", "", "", "set", "relying party"},
		{"passkey", "", "http://lc.example.com", "set", "relying party"},
		{"passkey", "", "https://10.0.0.1", "set", "relying party"},
	} {
		t.Run(tc.base+" "+tc.want+" "+tc.publicURL, func(t *testing.T) {
			c := mustGateConfig(t, [3]string{"g", tc.base, tc.change})
			c.Env.PublicURL = tc.publicURL
			if tc.secretKey == "" {
				c.Env.SecretKey = ""
			}
			wantError(t, resolveAuth(c), tc.want)
		})
	}
}

func TestResolveAuth_RefusesGatesThatDoNotGoTogether(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gates [][3]string
		want  string
	}{
		{"a bad name", [][3]string{{"Bad Name", "token", ""}}, "invalid gate name"},
		{"two token gates", [][3]string{{"a", "token", ""}, {"b", "token", ""}}, "at most one"},
		{"two passkey gates", [][3]string{{"a", "passkey", ""}, {"b", "passkey", ""}}, "at most one"},
		{"two device gates", [][3]string{{"a", "device", ""}, {"b", "device", ""}}, "at most one"},
		{"two SCIM gates", [][3]string{{"a", "scim", ""}, {"b", "scim", ""}}, "at most one"},
		// Header gates of one preset read the same headers, and the edge
		// filter strips a gate's headers from a peer outside ITS CIDRs before
		// the next gate looks: behind different proxies they would refuse
		// each other's people.
		{"one preset behind two proxies", [][3]string{{"a", "hmac", ""}, {"b", "hmac", "trusted_proxy_cidrs: [10.9.0.0/16]"}}, "trusted_proxy_cidrs"},
	} {
		t.Run(tc.name, func(t *testing.T) { wantError(t, resolveAuth(mustGateConfig(t, tc.gates...)), tc.want) })
	}
	// A tenant's sign-in policy cannot name a gate that is no login option.
	c := mustGateConfig(t, [3]string{"cli", "device", ""})
	c.Auth.TenantPolicies = map[string]AuthTenantPolicyConfig{"acme": {Gates: []string{"cli"}}}
	wantError(t, resolveAuth(c), "tenant_policies")

	mustResolve(t, mustGateConfig(t, [3]string{"a", "hmac", ""}, [3]string{"b", "hmac", "secret_env: LOOMCYCLE_GATE_OTHER_SECRET"}))
	mustResolve(t, mustGateConfig(t, [3]string{"a", "hmac", ""}, [3]string{"cf", "cf", ""}))
}

// Strict mode needs a gate a person can sign in through. A passkey is
// registered from another gate's session, and the rest sign in programs.
func TestResolveAuth_StrictNeedsAnInteractiveGate(t *testing.T) {
	const assertOnly, browser = "", "callback_url: 'https://gate.example/login'"
	for _, tc := range []struct {
		base, change string
		want         string // "" loads
	}{
		{"token", "", ""}, {"password", "", ""}, {"oidc", "", ""}, {"oauth", "", ""}, {"cf", "", ""},
		{"external", browser, ""},
		{"external", assertOnly, "interactive gate"},
		{"awsiam", "", "interactive gate"}, {"passkey", "", "interactive gate"}, {"device", "", "interactive gate"}, {"scim", "", "interactive gate"},
		// It needs a way in that people can find.
		{"oidc", "hidden: true", "not hidden"},
	} {
		t.Run(tc.base+" "+tc.change, func(t *testing.T) {
			c := mustGateConfig(t, [3]string{"g", tc.base, tc.change})
			c.Auth.Mode = AuthModeStrict
			wantRefusal(t, resolveAuth(c), tc.want)
		})
	}
}

// Gates that sign in no browser are not on the login page, and do not take
// the implicit token gate off it.
func TestLoginGates_OffersOnlyWhatABrowserCanUse(t *testing.T) {
	p := mustResolve(t, mustGateConfig(t, [3]string{"paste", "token", ""}, [3]string{"cli", "device", ""},
		[3]string{"okta", "scim", ""}, [3]string{"bot", "external", ""},
		[3]string{"tg", "external", "public_key: { x: PUAXw-hDiVqStwqnTRt-vJyYLM8uxJaMwM1V8Sr0Zgw }, callback_url: 'https://gate.example/login'"}))
	var names []string
	for _, g := range p.LoginGates() {
		names = append(names, g.Name)
	}
	if !reflect.DeepEqual(names, []string{"paste", "tg"}) {
		t.Errorf("login gates = %v, want paste and tg", names)
	}
	p = mustResolve(t, mustGateConfig(t, [3]string{"bot", "external", ""}))
	if g := p.LoginGates(); len(g) != 1 || g[0].Kind != AuthGateKindToken {
		t.Errorf("beside a bridge alone: login gates = %+v, want the token gate", g)
	}
	// Strict mode offers the listed gates only.
	c := mustGateConfig(t, [3]string{"people", "oidc", ""})
	c.Auth.Mode = AuthModeStrict
	if g := mustResolve(t, c).LoginGates(); len(g) != 1 || g[0].Name != "people" {
		t.Errorf("strict: login gates = %+v, want people alone", g)
	}
}

func TestResolveAuth_PasswordGate(t *testing.T) {
	g := mustGate(t, "password", "")
	if pw := g.Password; g.Label != "g" || pw.RequireMFA || pw.InviteDefaultTTL != 168*time.Hour || pw.InviteMaxTTL != 720*time.Hour || pw.ResetTTL != time.Hour ||
		pw.MaxFailures != 10 || pw.Lockout != 15*time.Minute || pw.Trusted || pw.ManagerMayRecoverOwners || pw.NewUserGroups != nil || pw.NewUserStatus != "active" {
		t.Errorf("token-mode defaults = %+v", pw)
	}
	list := writeYAML(t, t.TempDir(), "deny.txt", "hunter2hunter2\n")
	pw := mustGate(t, "password", "trusted: true, allowed_return_to: ['https://site.example/welcome', 'http://localhost:3000/'], "+
		"password: { denylist_file: '"+list+"', max_failures: 5, lockout_minutes: 30 }, "+
		"new_user: { access_mode: tenant, groups: [staff], status: pending }, manager_groups: [' kb-editors', kb-editors, reviewers]").Password
	if pw.MaxFailures != 5 || pw.Lockout != 30*time.Minute || pw.DenylistFile != list || !reflect.DeepEqual(pw.NewUserGroups, []string{"staff"}) || len(pw.AllowedReturnTo) != 2 ||
		pw.NewUserStatus != "pending" || !reflect.DeepEqual(pw.ManagerGroups, []string{"kb-editors", "reviewers"}) {
		t.Errorf("written = %+v", pw)
	}
	// D3: MFA is required by default in strict mode.
	for change, want := range map[string]bool{"": true, "require_mfa: false": false} {
		c := mustGateConfig(t, [3]string{"g", "password", change})
		c.Auth.Mode = AuthModeStrict
		if got := mustResolve(t, c).Gates[0].Password.RequireMFA; got != want {
			t.Errorf("strict, %q: require_mfa = %v, want %v", change, got, want)
		}
	}
}

func TestResolveAuth_DeviceGate(t *testing.T) {
	c := mustGateConfig(t, [3]string{"cli", "device", ""})
	p := mustResolve(t, c)
	if g, ok := p.DeviceGate(); !ok || g.Device.TokenTTL != 12*time.Hour || g.Device.RatePerMinute != 0 {
		t.Errorf("defaults = %+v %v", g.Device, ok)
	}
	if d := mustGate(t, "device", "token_ttl: 2h, rate: { per_minute: 30, burst: 5 }").Device; d.TokenTTL != 2*time.Hour || d.RatePerMinute != 30 || d.RateBurst != 5 {
		t.Errorf("written = %+v", d)
	}
}

// A SCIM gate takes its tenant from the token that calls it, unless fixed.
func TestResolveAuth_SCIMGate(t *testing.T) {
	c := mustGateConfig(t, [3]string{"okta", "scim", "trusted: true, max_sync_removals: '3', identity_map: { groups: { provision: true }, authoritative_for_users: true }"})
	g, ok := mustResolve(t, c).SCIMGate()
	if !ok || g.Identity == nil || g.SCIM == nil {
		t.Fatalf("SCIMGate = %+v %v", g, ok)
	}
	if m := g.Identity; m.Tenant != "" || m.Provision != ProvisionAuto || !m.SyncGroups || !m.AuthoritativeForUsers {
		t.Errorf("identity map = %+v", m)
	}
	if g.SCIM.RemovalCeiling(1000) != 3 || g.SCIM.CreateCeiling() != DefaultSCIMMaxSyncCreates {
		t.Errorf("ceilings = %d removals, %d creates", g.SCIM.RemovalCeiling(1000), g.SCIM.CreateCeiling())
	}
	g = mustGate(t, "scim", "max_sync_creates: 50, identity_map: { tenant: acme }")
	if g.SCIM.CreateCeiling() != 50 || g.Identity.Tenant != "acme" {
		t.Errorf("written: %d creates, tenant %q", g.SCIM.CreateCeiling(), g.Identity.Tenant)
	}
}

func TestResolveAuth_EdgeGates(t *testing.T) {
	cf := mustGate(t, "cf", "")
	if h := cf.Header; h.TeamDomain != "acme.cloudflareaccess.com" || h.Audience != "aud-tag" || h.TrustedProxyCIDRs[0] != netip.MustParsePrefix("172.18.0.0/16") || cf.Identity.Tenant != "acme" {
		t.Errorf("cloudflare gate = %+v", h)
	}
	if h := mustGate(t, "alb", "").Header; h.ALBRegion != "eu-west-1" {
		t.Errorf("alb region = %q", h.ALBRegion)
	}
	if h := mustGate(t, "hmac", "").Header; h.SecretEnv != "LOOMCYCLE_GATE_PROXY_SECRET" || h.TrustedProxyCIDRs[0] != netip.MustParsePrefix("127.0.0.1/32") {
		t.Errorf("forward-auth gate = %+v", h)
	}
	mustGate(t, "cf", "trusted: true, identity_map: { new_user: { access_mode: tenant } }")
	// server_id defaults to the public URL's host.
	if g := mustGate(t, "awsiam", `server_id: "", identity_map: { subject: arn }`); g.AWSIAM.ServerID != "lc.example" || len(g.AWSIAM.AllowedARNs) != 1 || g.Identity.SubjectClaim != "arn" {
		t.Errorf("awsiam gate = %+v / %+v", g.AWSIAM, g.Identity)
	}
}

func TestResolveAuth_OIDCGate(t *testing.T) {
	g := mustGate(t, "oidc", "preset: keycloak, issuer: 'https://idp.example/realms/acme'")
	if o := g.OIDC; g.Identity.Tenant != "acme" || o.ClientSecret != gateSecret || o.RedirectURI != "https://lc.example/v1/_auth/complete/g" || strings.Join(o.Scopes, " ") != "openid email profile" {
		t.Errorf("oidc = %+v", o)
	}
	const wellKnown = "/.well-known/openid-configuration"
	for _, tc := range []struct {
		base, change   string
		issuer, disco  string
		issuerTemplate bool
	}{
		{"google", "allow_any_account: false, allowed_domains: [ACME.com]", GoogleIssuer, GoogleIssuer + wellKnown, false},
		{"entra", "", EntraAuthority + "/" + entraTID1 + "/v2.0", EntraAuthority + "/" + entraTID1 + "/v2.0" + wellKnown, false},
		{"entra", "allowed_tids: [" + entraTID1 + ", " + entraTID2 + "]", EntraAuthority + "/{tenantid}/v2.0", EntraAuthority + "/organizations/v2.0" + wellKnown, true},
		{"oidc", "preset: cognito, issuer: 'https://cognito-idp.eu-west-1.amazonaws.com/eu-west-1_AbC123'",
			"https://cognito-idp.eu-west-1.amazonaws.com/eu-west-1_AbC123", "https://cognito-idp.eu-west-1.amazonaws.com/eu-west-1_AbC123" + wellKnown, false},
		{"oidc", "preset: auth0, issuer: 'https://acme.eu.auth0.com/'", "https://acme.eu.auth0.com/", "https://acme.eu.auth0.com" + wellKnown, false},
		{"oidc", "preset: identity-center, issuer: 'https://identitycenter.example/ssoins-1'", "https://identitycenter.example/ssoins-1", "https://identitycenter.example/ssoins-1" + wellKnown, false},
		{"oidc", "preset: keycloak, issuer: 'https://idp.example/realms/acme'", "https://idp.example/realms/acme", "https://idp.example/realms/acme" + wellKnown, false},
		{"oidc", "issuer: 'http://127.0.0.1:9000', discovery_url: 'http://127.0.0.1:9000/disco'", "http://127.0.0.1:9000", "http://127.0.0.1:9000/disco", false},
		// A look-alike host is not Google.
		{"oidc", "issuer: 'https://accounts.google.com.evil.example'", "https://accounts.google.com.evil.example", "https://accounts.google.com.evil.example" + wellKnown, false},
	} {
		if o := mustGate(t, tc.base, tc.change).OIDC; o.Issuer != tc.issuer || o.DiscoveryURL != tc.disco || o.IssuerTemplate != tc.issuerTemplate {
			t.Errorf("%s with %q = %+v", tc.base, tc.change, o)
		}
	}
}

// Open to any Google account, a stranger waits for approval or is not made.
func TestResolveAuth_GoogleAllowAnyAccount(t *testing.T) {
	if o := mustGate(t, "google", "identity_map: { provision: auto, new_user: { status: pending } }").OIDC; !o.AnyAccount || len(o.AllowedDomains) != 0 {
		t.Errorf("oidc = %+v", o)
	}
	mustGate(t, "google", "identity_map: { provision: known }")
	// The deployment floor may be the one holding new users.
	c := mustGateConfig(t, [3]string{"g", "google", "identity_map: { provision: auto }"})
	c.Auth.Lifecycle.NewUser.Status = UserStatusPending
	mustResolve(t, c)
}

func TestResolveAuth_OAuthGate(t *testing.T) {
	g := mustGate(t, "oauth", "allow_any_account: false, allowed_orgs: [acme], require_org: true")
	if o := g.OAuth; g.Identity == nil || o.ClientSecret != gateSecret || o.RedirectURI != "https://lc.example/v1/_auth/complete/g" || !o.RequireOrg {
		t.Errorf("gate = %+v", o)
	}
	for _, tc := range []struct {
		change     string
		baseURL    string
		trustEmail bool
	}{
		{"", "", true},
		{"preset: gitlab", "", true},
		{"base_url: 'https://GitHub.com/', allow_any_account: false, allowed_orgs: [acme], require_org: true", "", true},
		{"preset: gitlab, base_url: 'https://gitlab.com', allow_any_account: false, allowed_orgs: [acme], require_org: true", "", true},
		// A self-managed instance controls its own accounts, so it needs no
		// org rule, and is not trusted for e-mail unless told to.
		{"base_url: 'https://git.acme.example', allow_any_account: false", "https://git.acme.example", false},
		{"preset: gitlab, base_url: 'https://git.acme.example', allow_any_account: false", "https://git.acme.example", false},
	} {
		if o := mustGate(t, "oauth", tc.change).OAuth; o.BaseURL != tc.baseURL || o.TrustEmail != tc.trustEmail {
			t.Errorf("%q: base_url %q, trust_email %v; want %q, %v", tc.change, o.BaseURL, o.TrustEmail, tc.baseURL, tc.trustEmail)
		}
	}
}

// The subjects, tenants and groups a gate may take, beside the refused ones.
func TestResolveAuth_AcceptsAnIdentityMap(t *testing.T) {
	for _, tc := range [][2]string{
		{"oidc", "identity_map: { subject: sub }"},
		{"entra", "identity_map: { subject: oid }"},
		{"awsiam", "identity_map: { subject: arn }"},
		{"cf", "identity_map: { subject: sub }"},
		{"oidc", "identity_map: { subject: email, subject_claim_immutable: true }"},
		{"oidc", "preset: keycloak, identity_map: { subject: preferred_username, subject_claim_immutable: true }"},
		{"cf", "identity_map: { subject: email, subject_claim_immutable: true }"},
		{"external", "identity_map: { subject: email, subject_claim_immutable: true }"},
		{"oauth", "identity_map: { subject: sub }"},
		{"oauth", "identity_map: { tenant: '', tenant_claim: email_domain, allowed_tenants: { acme.example: acme } }"},
		{"oauth", "trusted: true, identity_map: { groups: {} }"},
	} {
		mustGate(t, tc[0], tc[1])
	}
}

func TestPasskeyRP_IsThePublicURLsHostAndOrigin(t *testing.T) {
	for in, want := range map[string]AuthPasskeyRP{
		"https://LC.Example.com":        {ID: "lc.example.com", Origin: "https://lc.example.com"},
		"https://lc.example.com:8443/x": {ID: "lc.example.com", Origin: "https://lc.example.com:8443"},
		"http://localhost:8080":         {ID: "localhost", Origin: "http://localhost:8080"},
	} {
		got, err := passkeyRP(in)
		if err != nil || *got != want {
			t.Errorf("%s: %+v %v, want %+v", in, got, err, want)
		}
	}
	// WebAuthn needs a secure context and a domain name.
	for in, want := range map[string]string{
		"":                      "is not set",
		"http://lc.example.com": "must be https",
		"https://192.168.0.77":  "is an IP address",
		"https://[::1]":         "is an IP address",
		"http://127.0.0.1:8080": "is an IP address",
		"lc.example.com":        "not an absolute URL",
	} {
		t.Run(in, func(t *testing.T) {
			_, err := passkeyRP(in)
			wantError(t, err, want)
		})
	}
}

// A password gate offers passkeys when the public URL can be a relying
// party, and simply does not otherwise (it predates them).
func TestResolveAuth_WhoOffersPasskeys(t *testing.T) {
	p := mustResolve(t, mustGateConfig(t, [3]string{"keys", "passkey", "label: Passkey"}))
	if g, ok := p.PasskeyGate(); !ok || g.Name != "keys" || p.Passkeys == nil || p.Passkeys.ID != "lc.example" {
		t.Errorf("PasskeyGate = %+v %v, relying party %+v", g, ok, p.Passkeys)
	}
	c := mustGateConfig(t, [3]string{"local", "password", ""})
	if mustResolve(t, c).Passkeys == nil {
		t.Error("a password gate on a domain offers no passkeys")
	}
	c.Env.PublicURL = "https://192.168.0.77"
	if rp := mustResolve(t, c).Passkeys; rp != nil {
		t.Errorf("passkeys offered on an IP address: %+v", rp)
	}
}

// A gate key this version does not know fails the load instead of being
// dropped: a config written for a newer runtime (new_user.status: pending on
// a runtime that cannot hold anyone for approval) must not start fail-open.
func TestLoad_UnknownGateKeysFailTheLoad(t *testing.T) {
	t.Setenv("LOOMCYCLE_SECRET_KEY", "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
	t.Setenv("LOOMCYCLE_PUBLIC_URL", "https://lc.example")
	t.Setenv(gateSecretEnv, gateSecret)
	local := func(keys string) string { return "auth: { gates: { local: { kind: password, " + keys + " } } }\n" }
	refuseYAML(t, local("require_approval: true"), "unknown key")
	refuseYAML(t, local("new_user: { access_mode: isolated, approval: pending }"), "unknown key")
	mustLoadYAML(t, local("new_user: { access_mode: isolated, status: pending }"))
	// The keys of the kinds inlined into the entry are known too.
	mustLoadYAML(t, "auth: { gates: { gh: { "+gateBases["oauth"]+" } } }\n")
}
