package config

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// lifecycle resolves an auth.lifecycle block.
func lifecycle(t *testing.T, src string) (AuthNewUser, error) {
	t.Helper()
	var c AuthLifecycleConfig
	if err := yaml.Unmarshal([]byte(src), &c); err != nil {
		t.Fatal(err)
	}
	return resolveLifecycle(c)
}

func mustLifecycle(t *testing.T, src string) AuthNewUser {
	t.Helper()
	nu, err := lifecycle(t, src)
	if err != nil {
		t.Fatal(err)
	}
	return nu
}

// identityMap resolves an identity_map block over the deployment's floor.
func identityMap(t *testing.T, src string, floor AuthNewUser, trusted bool) (*AuthIdentityMap, error) {
	t.Helper()
	var c *AuthIdentityMapConfig
	if err := yaml.Unmarshal([]byte(src), &c); err != nil {
		t.Fatal(err)
	}
	return resolveIdentityMap("g", c, floor, trusted)
}

func mustIdentityMap(t *testing.T, src string, floor AuthNewUser, trusted bool) *AuthIdentityMap {
	t.Helper()
	m, err := identityMap(t, src, floor, trusted)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestResolveLifecycle_TheDeploymentFloor(t *testing.T) {
	want := AuthNewUser{AccessMode: "isolated", Groups: []string{"everyone", "new-users"}, Status: "active", TokenTTL: 12 * time.Hour}
	if nu := mustLifecycle(t, "{}"); !reflect.DeepEqual(nu, want) {
		t.Errorf("defaults = %+v, want %+v", nu, want)
	}
	// A zero policy (a Config built without validate) reads the same floor.
	if got := (AuthPolicy{}).NewUserFloor(); !reflect.DeepEqual(got, want) {
		t.Errorf("zero policy floor = %+v", got)
	}
	want = AuthNewUser{AccessMode: "isolated", Groups: []string{"everyone"}, Status: "pending", TokenTTL: time.Hour}
	if nu := mustLifecycle(t, "new_user: { status: pending, groups: [everyone], token_ttl: 1h }"); !reflect.DeepEqual(nu, want) {
		t.Errorf("written = %+v, want %+v", nu, want)
	}
	for _, tc := range []struct{ newUser, want string }{
		// What strangers get unasked may never be tenant reach.
		{"access_mode: tenant", "must be isolated"},
		{"access_mode: admin", "want isolated or tenant"},
		{"status: approved", "want active or pending"},
		{"groups: [bad name]", "is not a group name"},
		{"token_ttl: 1000h", "at most 720h"},
		{"budget: {}", "budget"},
		{"budget: { soft_limit: -1 }", "budget"},
		{"budget: { hard_limit: -5 }", "budget"},
	} {
		t.Run(tc.newUser, func(t *testing.T) {
			_, err := lifecycle(t, "new_user: { "+tc.newUser+" }")
			wantError(t, err, tc.want)
		})
	}
}

// auth.lifecycle is the floor every gate that provisions starts from.
func TestResolveAuth_LifecycleIsTheFloorOfAGate(t *testing.T) {
	c := mustGateConfig(t, [3]string{"ci", "awsiam", ""})
	c.Auth.Lifecycle.NewUser.Status = "pending"
	p := mustResolve(t, c)
	if f := p.NewUserFloor(); f.Status != "pending" || f.AccessMode != "isolated" {
		t.Errorf("floor = %+v", f)
	}
	if got := p.Gates[0].Identity.NewUser.Status; got != "pending" {
		t.Errorf("the gate's new users get status %q, want the floor's pending", got)
	}
}

func TestResolveIdentityMap_Resolves(t *testing.T) {
	m := mustIdentityMap(t, "tenant: acme", defaultLifecycle(), false)
	if m.Tenant != "acme" || m.SubjectClaim != "sub" || m.Provision != ProvisionKnown || m.SyncGroups || m.Trusted || !reflect.DeepEqual(m.NewUser, defaultLifecycle()) {
		t.Errorf("defaults = %+v", m)
	}
	m = mustIdentityMap(t, "{ tenant: acme, provision: auto, groups: { claim: groups, provision: true, map: { hr-admins: admins } } }", defaultLifecycle(), true)
	if !m.SyncGroups || m.GroupsClaim != "groups" || !m.GroupsProvision || m.GroupMap["hr-admins"] != "admins" || m.Provision != ProvisionAuto {
		t.Errorf("groups = %+v", m)
	}
	// E-mail domains are matched lower-case.
	m = mustIdentityMap(t, "{ tenant_claim: email_domain, allowed_tenants: { ACME.com: acme } }", defaultLifecycle(), false)
	if m.AllowedTenants["acme.com"] != "acme" {
		t.Errorf("allowed tenants = %+v", m.AllowedTenants)
	}
}

func TestResolveIdentityMap_Refuses(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		// Nothing resolves to the shared "" tenant by accident: a map must
		// name a tenant, and a claim must go through an allowlist of real
		// tenant ids.
		{"null", "identity_map: required"},
		{"{}", "set tenant (one tenant)"},
		{"{ tenant: a, tenant_claim: hd, allowed_tenants: { x: a } }", "not both"},
		{"{ tenant_claim: hd }", "required with tenant_claim"},
		{"{ tenant_claim: hd, allowed_tenants: { acme.com: '' } }", "the shared tenant cannot be named"},
		{"{ tenant_claim: hd, allowed_tenants: { acme.com: _shared } }", "the shared tenant cannot be named"},
		{"{ tenant: a/b }", "is not a tenant id"},
		{"{ tenant: a, allowed_tenants: { x: a } }", "applies only with tenant_claim"},

		{"{ tenant: acme, provision: always }", "want never, known or auto"},
		{"{ tenant: acme, groups: { map: { x: not a name } } }", "must be a group name"},
	} {
		t.Run(tc.src, func(t *testing.T) {
			_, err := identityMap(t, tc.src, defaultLifecycle(), true)
			wantError(t, err, tc.want)
		})
	}
}

// D12: an untrusted gate cannot raise what a new user gets, nor sync groups.
func TestResolveIdentityMap_OnlyATrustedGateGoesBeyondTheFloor(t *testing.T) {
	const pending = "new_user: { status: pending }"
	const budget = "new_user: { budget: { soft_limit: 100, hard_limit: 1000 } }"
	for _, tc := range []struct {
		name, floor, src string
		want             string // "" when it only narrows
	}{
		{"tenant reach", "{}", "new_user: { access_mode: tenant }", "trusted: true"},
		{"an extra group", "{}", "new_user: { groups: [everyone, staff] }", "trusted: true"},
		{"skipping a pending approval", pending, "new_user: { status: active }", "trusted: true"},
		{"group sync", "{}", "groups: { claim: groups }", "trusted: true"},
		{"fewer groups, pending", "{}", "new_user: { groups: [everyone], status: pending }", ""},
		// A budget looser than the deployment's is a higher tier, or a tier
		// left off.
		{"a higher hard limit", budget, "new_user: { budget: { soft_limit: 100, hard_limit: 5000 } }", "budget"},
		{"a higher soft limit", budget, "new_user: { budget: { soft_limit: 500, hard_limit: 1000 } }", "budget"},
		{"no hard limit", budget, "new_user: { budget: { soft_limit: 100 } }", "budget"},
		{"a tighter budget", budget, "new_user: { budget: { soft_limit: 10, hard_limit: 20 } }", ""},
		{"a budget over no floor", "{}", "new_user: { budget: { soft_limit: 10, hard_limit: 20 } }", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			floor, src := mustLifecycle(t, tc.floor), "{ tenant: acme, "+tc.src+" }"
			_, err := identityMap(t, src, floor, false)
			wantRefusal(t, err, tc.want)
			mustIdentityMap(t, src, floor, true)
		})
	}
	m := mustIdentityMap(t, "{ tenant: acme, new_user: { groups: [everyone], status: pending } }", defaultLifecycle(), false)
	if m.NewUser.Status != "pending" || !reflect.DeepEqual(m.NewUser.Groups, []string{"everyone"}) {
		t.Errorf("narrowed = %+v", m.NewUser)
	}
}

// A new user's budget (RFC AW's soft and hard tiers) comes from the
// deployment floor when the gate sets none; a gate's own replaces it.
func TestResolveIdentityMap_NewUserBudgetIsInherited(t *testing.T) {
	floor := mustLifecycle(t, "new_user: { budget: { hard_limit: 1000 } }")
	tiers := func(src string) string {
		b := mustIdentityMap(t, src, floor, false).NewUser.Budget
		if b == nil || b.HardLimit == nil {
			return "none"
		}
		if b.SoftLimit == nil {
			return fmt.Sprint("hard ", *b.HardLimit)
		}
		return fmt.Sprint("soft ", *b.SoftLimit, " hard ", *b.HardLimit)
	}
	if got := tiers("{ tenant: acme }"); got != "hard 1000" {
		t.Errorf("inherited budget = %s", got)
	}
	if got := tiers("{ tenant: acme, new_user: { budget: { soft_limit: 10, hard_limit: 20 } } }"); got != "soft 10 hard 20" {
		t.Errorf("the gate's own budget = %s", got)
	}
}

func TestAuthIdentityMap_LandsIn(t *testing.T) {
	one := &AuthIdentityMap{Tenant: "acme"}
	many := &AuthIdentityMap{TenantClaim: "hd", AllowedTenants: map[string]string{"a.com": "acme", "b.com": "beta"}}
	for _, c := range []struct {
		m      *AuthIdentityMap
		tenant string
		want   bool
	}{{one, "acme", true}, {one, "beta", false}, {one, "", false}, {many, "beta", true}, {many, "a.com", false}, {nil, "acme", false}} {
		if got := c.m.LandsIn(c.tenant); got != c.want {
			t.Errorf("%+v.LandsIn(%q) = %v", c.m, c.tenant, got)
		}
	}
}

// identity_map.invitations (RFC IV) loads only on a gate that takes the
// provider's own id as the identity: the address finds the invitation once.
func TestResolveAuth_GateInvitations(t *testing.T) {
	const on = "identity_map: { invitations: true"
	for _, tc := range []struct {
		name, base, change string
		want               string // "" loads
	}{
		{"any google account, known", "google", on + ", provision: known }", ""},
		{"any google account, auto and pending", "google", on + ", provision: auto, new_user: { status: pending } }", ""},
		{"generic with its domains", "oidc", on + ", invitation_domains: [corp.example] }", ""},
		{"keycloak with its domains", "oidc", "preset: keycloak, " + on + ", invitation_domains: [corp.example, Other.Example] }", ""},

		{"keyed on the address", "google", on + ", subject: email, subject_claim_immutable: true }", "the provider's own id"},
		// Such a provider can call any address verified.
		{"generic without domains", "oidc", on + " }", "invitation_domains"},
		{"keycloak without domains", "oidc", "preset: keycloak, " + on + " }", "invitation_domains"},
		{"auth0 without domains", "oidc", "preset: auth0, " + on + " }", "invitation_domains"},
		{"okta without domains", "oidc", "preset: okta, " + on + " }", "invitation_domains"},
		{"not a domain", "oidc", on + ", invitation_domains: ['*.example'] }", "is not a domain"},
		{"an address for a domain", "oidc", on + ", invitation_domains: [a@corp.example] }", "is not a domain"},
		{"entra verifies no address", "entra", on + ", invitation_domains: [corp.example] }", "entra"},
		{"google with domains", "google", on + ", invitation_domains: [corp.example] }", "does not apply to preset google"},
		{"domains with nothing to do", "oidc", "identity_map: { invitation_domains: [corp.example] }", "applies only with invitations"},
		{"provision never", "google", on + ", provision: never }", "provision: never"},
		// Loosens nothing: a stranger still may not make a working user.
		{"any account, auto and active", "google", on + ", provision: auto }", "allow_any_account"},
		{"kind oauth", "oauth", on + " }", "invitations: applies only to kind: oidc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := resolveGate(t, tc.base, tc.change)
			wantRefusal(t, err, tc.want)
			if tc.want == "" && !g.Identity.Invitations {
				t.Error("the option did not resolve")
			}
		})
	}
	if mustGate(t, "google", "").Identity.Invitations {
		t.Error("invitations are on by default")
	}
	if got := mustGate(t, "oidc", on+", invitation_domains: [' Corp.EXAMPLE '] }").Identity.InvitationDomains; !reflect.DeepEqual(got, []string{"corp.example"}) {
		t.Errorf("domains = %v, want lower-cased", got)
	}
}
