package config

import (
	"slices"
	"testing"
)

// googleTenants changes a bare google gate to one that sends people to
// several tenants (RFC JK); end closes its identity_map.
func googleTenants(end string) string {
	return `trusted: true, identity_map: { tenants: [staff, cust-a, lobby], rules: [
    { claim: hd, equals: Example.com, tenant: staff, provision: auto, new_user: { access_mode: tenant, groups: [team], status: active } },
    { claim: hd, equals: partner.example, tenant: cust-a }], ` + end + " }"
}

func TestTenantRules_Resolve(t *testing.T) {
	p := mustResolve(t, mustGateConfig(t, [3]string{"g", "google-bare", googleTenants("invitations: true")}))
	m := p.Gates[0].Identity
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
	if got := p.FloorGroups()["team"]; len(got) != 1 {
		t.Errorf("floor groups of the rule = %v", got)
	}

	m = mustGate(t, "google-bare", googleTenants("otherwise: { tenant: lobby }")).Identity
	if one, ok := m.ForOtherwise(); !ok || one.Tenant != "lobby" || one.NewUser.Status != UserStatusPending || one.SeveralTenants() {
		t.Errorf("otherwise = %+v, %v; want pending users in lobby", one, ok)
	}
	mustGate(t, "google-bare", googleTenants("otherwise: refuse"))
	// Another provider's claim.
	mustGate(t, "oidc", "identity_map: { tenant: '', tenants: [a], rules: [{ claim: dept, equals: Sales, tenant: a, provision: auto }] }")
}

func TestTenantRules_DoNotLoad(t *testing.T) {
	rule := func(r string) string { return "tenants: [a, b], rules: [{ " + r + " }]" }
	for name, tc := range map[string]struct{ identityMap, want string }{
		"a tenant too":              {"tenants: [a], tenant: a", "tenant does not apply"},
		"a tenant claim too":        {"tenants: [a], tenant_claim: hd, allowed_tenants: { x.example: a }", "tenant_claim does not apply"},
		"provision for the gate":    {"tenants: [a], provision: auto", "provision does not apply"},
		"new_user for the gate":     {"tenants: [a], new_user: { status: pending }", "new_user does not apply"},
		"group sync":                {"tenants: [a], groups: { claim: groups }", "groups does not apply"},
		"same_subject_as":           {"tenants: [a], same_subject_as: other", "same_subject_as applies only to kind: external"},
		"legacy_subject_prefix":     {"tenants: [a], legacy_subject_prefix: x-", "legacy_subject_prefix applies only to kind: external"},
		"the shared tenant":         {"tenants: ['']", "not a tenant id"},
		"a tenant twice":            {"tenants: [a, a]", "listed twice"},
		"rules without tenants":     {"tenant: a, rules: [{ claim: hd, equals: x.example, tenant: a }]", "only with tenants"},
		"otherwise without tenants": {"tenant: a, otherwise: refuse", "only with tenants"},
		"a rule's unlisted tenant":  {rule("claim: hd, equals: x.example, tenant: c"), "is not one of"},
		"an unlisted otherwise":     {"tenants: [a], otherwise: { tenant: c }", "is not one of"},
		"otherwise is a word":       {"tenants: [a], otherwise: allow", "want refuse"},
		"otherwise without tenant":  {"tenants: [a], otherwise: {}", "want refuse"},
		"otherwise with a status":   {"tenants: [a], otherwise: { tenant: a, status: active }", "unknown key"},
		"a misspelled rule key":     {rule("claim: hd, equals: x.example, tenant: a, provison: auto"), "unknown key"},
		"the address's domain":      {rule("claim: email_domain, equals: x.example, tenant: a"), "does not say who controls"},
		"google by another claim":   {rule("claim: email, equals: a@x.example, tenant: a"), "takes only hd"},
		"no value":                  {rule("claim: hd, tenant: a"), "equals: required"},
		"not a domain":              {rule("claim: hd, equals: '*', tenant: a"), "is not a domain"},
		"no claim":                  {rule("equals: x.example, tenant: a"), "is not a claim name"},
		"a bad provision":           {rule("claim: hd, equals: x.example, tenant: a, provision: always"), "want never, known or auto"},
		"the same rule twice": {"tenants: [a, b], rules: [{ claim: hd, equals: x.example, tenant: a }, { claim: hd, equals: X.example, tenant: b }]",
			"same claim and value"},
		"beyond the floor, untrusted": {rule("claim: hd, equals: x.example, tenant: a, new_user: { access_mode: tenant }"), "needs trusted: true"},
		"a rule's token_ttl":          {rule("claim: hd, equals: x.example, tenant: a, new_user: { token_ttl: 1h }"), "token_ttl"},
		"never, with invitations": {"tenants: [a], invitations: true, rules: [{ claim: hd, equals: x.example, tenant: a, provision: never }]",
			"never admits only"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := resolveGate(t, "google-bare", "identity_map: { "+tc.identityMap+" }")
			wantError(t, err, tc.want)
		})
	}
	_, err := resolveGate(t, "oauth", "identity_map: { tenant: '', tenants: [a] }")
	wantError(t, err, "applies only to kind: oidc")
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

// adopt_links moves the links of a hidden gate this one replaces. Only a gate
// whose every account the rules would send to the same tenant can be adopted.
func TestResolveAuth_AdoptLinks(t *testing.T) {
	const hd = "identity_map: { tenant: '', tenant_claim: "
	for _, tc := range []struct{ google, old, want string }{
		{"", "", ""},
		{"identity_map: { adopt_links: [nope] }", "", "no gate named"},
		{"identity_map: { adopt_links: [google] }", "", "this gate itself"},
		{"identity_map: { adopt_links: [old, old] }", "", "listed twice"},
		{"identity_map: { adopt_links: [a,b,c,d,e,f,g,h,i,j,k,l,m,n,o,p,q,r,s,t,u] }", "", "at most"},
		{"", "identity_map: { adopt_links: [google] }", "only with tenants"},
		{"", "allowed_domains: [example.com, Second.example]", "needs a rule for it"},
		{"", hd + "hd, allowed_tenants: { example.com: staff, second.example: staff } }", `by the domain "second.example"`},
		{"", "allowed_domains: [], allow_any_account: true, identity_map: { tenant: '', tenants: [staff], rules: [{ claim: hd, equals: Ruled.example, tenant: staff }] }",
			`by the domain "ruled.example"`},
		{"", hd + "email_domain, allowed_tenants: { example.com: staff } }", "chooses the tenant by email_domain"},
		{"", "preset: keycloak, allowed_domains: [], issuer: 'https://idp.example/realms/x'", "must both be preset: google"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			c := mustGateConfig(t, [3]string{"google", "google-bare", googleTenants("adopt_links: [old]")},
				[3]string{"old", "google", "hidden: true, allow_any_account: false, allowed_domains: [example.com], identity_map: { tenant: staff }"})
			changeGate(t, c, "google", tc.google)
			changeGate(t, c, "old", tc.old)
			err := resolveAuth(c)
			wantRefusal(t, err, tc.want)
			if err != nil {
				return
			}
			if g := c.ResolvedAuth.Gates; g[0].Hidden || !slices.Equal(g[0].Identity.AdoptLinks, []string{"old"}) || !g[1].Hidden {
				t.Errorf("gates = %+v", g)
			}
		})
	}
}
