package config

import (
	"slices"
	"strings"
	"testing"
)

// identity_map.invitations (RFC IV) loads only on a gate that takes the
// provider's own id as the identity: the address finds the invitation once.
func TestResolveAuth_GateInvitations(t *testing.T) {
	anyGoogle := func(m AuthIdentityMapConfig) AuthGateConfig {
		return AuthGateConfig{Preset: "google", AuthGateOAuthConfig: AuthGateOAuthConfig{AllowAnyAccount: true}, IdentityMap: &m}
	}
	on := func(preset string, domains ...string) AuthGateConfig {
		return AuthGateConfig{Preset: preset, Issuer: "https://idp.example/realms/acme",
			IdentityMap: &AuthIdentityMapConfig{Tenant: "acme", Invitations: true, InvitationDomains: domains}}
	}
	entra := on("entra", "corp.example")
	entra.Issuer, entra.AllowedTIDs = "", []string{"11111111-2222-3333-4444-555555555555"}
	unused := on("generic", "corp.example")
	unused.IdentityMap.Invitations = false
	google := anyGoogle(AuthIdentityMapConfig{Tenant: "acme", Invitations: true, InvitationDomains: []string{"corp.example"}})
	for name, g := range map[string]AuthGateConfig{
		"any google account, known": anyGoogle(AuthIdentityMapConfig{Tenant: "acme", Provision: ProvisionKnown, Invitations: true}),
		"any google account, auto and pending": anyGoogle(AuthIdentityMapConfig{Tenant: "acme", Provision: ProvisionAuto, Invitations: true,
			NewUser: &AuthNewUserConfig{Status: UserStatusPending}}),
		"generic with its domains":  on("generic", "corp.example"),
		"keycloak with its domains": on("keycloak", "corp.example", "Other.Example"),
	} {
		c := oidcConfig(t, "", g)
		if err := resolveAuth(c); err != nil {
			t.Errorf("%s: %v", name, err)
		} else if !c.ResolvedAuth.Gates[0].Identity.Invitations {
			t.Errorf("%s: the option did not resolve", name)
		}
	}
	// Off unless asked for.
	c := oidcConfig(t, "", anyGoogle(AuthIdentityMapConfig{Tenant: "acme"}))
	if err := resolveAuth(c); err != nil || c.ResolvedAuth.Gates[0].Identity.Invitations {
		t.Errorf("default = %+v, %v; want off", c.ResolvedAuth.Gates, err)
	}

	for name, tc := range map[string]struct {
		g    AuthGateConfig
		want string
	}{
		"keyed on the address": {anyGoogle(AuthIdentityMapConfig{Tenant: "acme", Subject: "email", SubjectClaimImmutable: true, Invitations: true}),
			"the provider's own id"},
		// Such a provider can call any address verified.
		"generic without domains":    {on("generic"), "invitation_domains"},
		"keycloak without domains":   {on("keycloak"), "invitation_domains"},
		"auth0 without domains":      {on("auth0"), "invitation_domains"},
		"okta without domains":       {on("okta"), "invitation_domains"},
		"not a domain":               {on("generic", "*.example"), "is not a domain"},
		"an address for a domain":    {on("generic", "a@corp.example"), "is not a domain"},
		"entra verifies no address":  {entra, "entra"},
		"google with domains":        {google, "does not apply to preset google"},
		"domains with nothing to do": {unused, "applies only with invitations"},
		"provision never":            {anyGoogle(AuthIdentityMapConfig{Tenant: "acme", Provision: ProvisionNever, Invitations: true}), "provision: never"},
		// Loosens nothing: a stranger still may not make a working user.
		"any account, auto and active": {anyGoogle(AuthIdentityMapConfig{Tenant: "acme", Provision: ProvisionAuto, Invitations: true}),
			"allow_any_account"},
	} {
		if err := resolveAuth(oidcConfig(t, "", tc.g)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error naming %q", name, err, tc.want)
		}
	}
	c = oidcConfig(t, "", on("generic", " Corp.EXAMPLE "))
	if err := resolveAuth(c); err != nil || !slices.Equal(c.ResolvedAuth.Gates[0].Identity.InvitationDomains, []string{"corp.example"}) {
		t.Errorf("domains = %v, %v; want lower-cased", c.ResolvedAuth.Gates, err)
	}
	oauth := oauthGateConfig(t, AuthGateConfig{Preset: "github", AuthGateOAuthConfig: AuthGateOAuthConfig{AllowAnyAccount: true},
		IdentityMap: &AuthIdentityMapConfig{Tenant: "acme", Invitations: true}})
	if err := resolveAuth(oauth); err == nil || !strings.Contains(err.Error(), "invitations: applies only to kind: oidc") {
		t.Errorf("kind oauth: %v", err)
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
