package config

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func tenantRulesGate(t *testing.T, gate string) (*Config, error) {
	t.Helper()
	var g AuthGateConfig
	if err := yaml.Unmarshal([]byte(gate), &g); err != nil {
		return nil, err
	}
	c := oidcConfig(t, "", g)
	return c, resolveAuth(c)
}

const googleTenants = `
preset: google
allow_any_account: true
trusted: true
identity_map:
  tenants: [staff, cust-a, lobby]
  rules:
    - { claim: hd, equals: Example.com, tenant: staff, provision: auto, new_user: { access_mode: tenant, groups: [team], status: active } }
    - { claim: hd, equals: partner.example, tenant: cust-a }
  invitations: true
`

func TestTenantRules_Resolve(t *testing.T) {
	c, err := tenantRulesGate(t, googleTenants)
	if err != nil {
		t.Fatal(err)
	}
	m := c.ResolvedAuth.Gates[0].Identity
	if !m.SeveralTenants() || !slices.Equal(m.Tenants, []string{"staff", "cust-a", "lobby"}) || m.Tenant != "" || m.Provision != "" ||
		m.OtherwiseTenant != "" || !m.Invitations || len(m.Rules) != 2 {
		t.Fatalf("map = %+v", m)
	}
	if r := m.Rules[0]; r.Equals != "example.com" || r.Tenant != "staff" || r.Provision != ProvisionAuto || r.NewUser.AccessMode != "tenant" {
		t.Errorf("rule 1 = %+v", r)
	}
	if r := m.Rules[1]; r.Provision != ProvisionKnown || r.NewUser.AccessMode != "isolated" {
		t.Errorf("rule 2 = %+v, want the defaults", r)
	}
	if !m.LandsIn("lobby") || m.LandsIn("nope") {
		t.Error("LandsIn does not follow tenants")
	}
	if _, ok := m.ForOtherwise(); ok {
		t.Error("the default for a stranger is not to refuse")
	}
	// An exemption that names a rule's group covers everybody the rule makes.
	if got := c.ResolvedAuth.FloorGroups()["team"]; len(got) != 1 {
		t.Errorf("floor groups of the rule = %v", got)
	}

	c, err = tenantRulesGate(t, strings.Replace(googleTenants, "invitations: true", "otherwise: { tenant: lobby }", 1))
	if err != nil {
		t.Fatal(err)
	}
	if one, ok := c.ResolvedAuth.Gates[0].Identity.ForOtherwise(); !ok || one.Tenant != "lobby" || one.NewUser.Status != UserStatusPending || one.SeveralTenants() {
		t.Errorf("otherwise = %+v, %v; want pending users in lobby", one, ok)
	}
	if _, err := tenantRulesGate(t, strings.Replace(googleTenants, "invitations: true", "otherwise: refuse", 1)); err != nil {
		t.Errorf("otherwise: refuse: %v", err)
	}
	if _, err := tenantRulesGate(t, "preset: keycloak\nissuer: https://idp.example/realms/acme\nidentity_map: { tenants: [a], rules: [{ claim: dept, equals: Sales, tenant: a, provision: auto }] }"); err != nil {
		t.Errorf("another provider's claim: %v", err)
	}
}

func TestTenantRules_DoNotLoad(t *testing.T) {
	google := func(m string) string {
		return "preset: google\nallow_any_account: true\nidentity_map: { " + m + " }"
	}
	rule := func(r string) string { return google("tenants: [a, b], rules: [{ " + r + " }]") }
	for name, tc := range map[string]struct{ gate, want string }{
		"a tenant too":              {google("tenants: [a], tenant: a"), "tenant does not apply"},
		"a tenant claim too":        {google("tenants: [a], tenant_claim: hd, allowed_tenants: { x.example: a }"), "tenant_claim does not apply"},
		"provision for the gate":    {google("tenants: [a], provision: auto"), "provision does not apply"},
		"new_user for the gate":     {google("tenants: [a], new_user: { status: pending }"), "new_user does not apply"},
		"group sync":                {google("tenants: [a], groups: { claim: groups }"), "groups does not apply"},
		"same_subject_as":           {google("tenants: [a], same_subject_as: other"), "same_subject_as applies only to kind: external"},
		"legacy_subject_prefix":     {google("tenants: [a], legacy_subject_prefix: x-"), "legacy_subject_prefix applies only to kind: external"},
		"the shared tenant":         {google("tenants: ['']"), "not a tenant id"},
		"a tenant twice":            {google("tenants: [a, a]"), "listed twice"},
		"rules without tenants":     {google("tenant: a, rules: [{ claim: hd, equals: x.example, tenant: a }]"), "only with tenants"},
		"otherwise without tenants": {google("tenant: a, otherwise: refuse"), "only with tenants"},
		"a rule's unlisted tenant":  {rule("claim: hd, equals: x.example, tenant: c"), "is not one of"},
		"an unlisted otherwise":     {google("tenants: [a], otherwise: { tenant: c }"), "is not one of"},
		"otherwise is a word":       {google("tenants: [a], otherwise: allow"), "want refuse"},
		"otherwise without tenant":  {google("tenants: [a], otherwise: {}"), "want refuse"},
		"otherwise with a status":   {google("tenants: [a], otherwise: { tenant: a, status: active }"), "unknown key"},
		"a misspelled rule key":     {rule("claim: hd, equals: x.example, tenant: a, provison: auto"), "unknown key"},
		"the address's domain":      {rule("claim: email_domain, equals: x.example, tenant: a"), "does not say who controls"},
		"google by another claim":   {rule("claim: email, equals: a@x.example, tenant: a"), "takes only hd"},
		"no value":                  {rule("claim: hd, tenant: a"), "equals: required"},
		"not a domain":              {rule("claim: hd, equals: '*', tenant: a"), "is not a domain"},
		"no claim":                  {rule("equals: x.example, tenant: a"), "is not a claim name"},
		"a bad provision":           {rule("claim: hd, equals: x.example, tenant: a, provision: always"), "want never, known or auto"},
		"the same rule twice": {google("tenants: [a, b], rules: [{ claim: hd, equals: x.example, tenant: a }, { claim: hd, equals: X.example, tenant: b }]"),
			"same claim and value"},
		"beyond the floor, untrusted": {rule("claim: hd, equals: x.example, tenant: a, new_user: { access_mode: tenant }"), "needs trusted: true"},
		"a rule's token_ttl":          {rule("claim: hd, equals: x.example, tenant: a, new_user: { token_ttl: 1h }"), "token_ttl"},
		"never, with invitations": {google("tenants: [a], invitations: true, rules: [{ claim: hd, equals: x.example, tenant: a, provision: never }]"),
			"never admits only"},
	} {
		if _, err := tenantRulesGate(t, tc.gate); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error naming %q", name, err, tc.want)
		}
	}
	oauth := oauthGateConfig(t, AuthGateConfig{Preset: "github", AuthGateOAuthConfig: AuthGateOAuthConfig{AllowAnyAccount: true},
		IdentityMap: &AuthIdentityMapConfig{Tenants: []string{"a"}}})
	if err := resolveAuth(oauth); err == nil || !strings.Contains(err.Error(), "applies only to kind: oidc") {
		t.Errorf("kind oauth: %v", err)
	}
}

func TestAuthIdentityMap_InvitableDomain(t *testing.T) {
	m := &AuthIdentityMap{Tenants: []string{"a", "b"}, Rules: []AuthTenantRule{{Claim: "dept", Equals: "x.example", Tenant: "b"},
		{Claim: "hd", Equals: "x.example", Tenant: "a"}}}
	for _, c := range []struct {
		domain, tenant string
		want           bool
	}{{"x.example", "a", true}, {"x.example", "b", false}, {"gmail.com", "b", true}} {
		if got := m.InvitableDomain(c.domain, c.tenant); got != c.want {
			t.Errorf("InvitableDomain(%q, %q) = %v", c.domain, c.tenant, got)
		}
	}
}
