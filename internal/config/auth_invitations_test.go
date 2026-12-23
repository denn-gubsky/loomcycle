package config

import (
	"strings"
	"testing"
)

// identity_map.invitations (RFC IV) loads only on a gate that takes the
// provider's own id as the identity: the address finds the invitation once.
func TestResolveAuth_GateInvitations(t *testing.T) {
	anyGoogle := func(m AuthIdentityMapConfig) AuthGateConfig {
		return AuthGateConfig{Preset: "google", AuthGateOAuthConfig: AuthGateOAuthConfig{AllowAnyAccount: true}, IdentityMap: &m}
	}
	entra := func(subject string) AuthGateConfig {
		return AuthGateConfig{Preset: "entra", AllowedTIDs: []string{"11111111-2222-3333-4444-555555555555"},
			IdentityMap: &AuthIdentityMapConfig{Tenant: "acme", Subject: subject, Invitations: true}}
	}
	for name, g := range map[string]AuthGateConfig{
		"any google account, known": anyGoogle(AuthIdentityMapConfig{Tenant: "acme", Provision: ProvisionKnown, Invitations: true}),
		"any google account, auto and pending": anyGoogle(AuthIdentityMapConfig{Tenant: "acme", Provision: ProvisionAuto, Invitations: true,
			NewUser: &AuthNewUserConfig{Status: UserStatusPending}}),
		"entra on oid": entra("oid"),
		"entra on sub": entra(""),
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
		"provision never": {anyGoogle(AuthIdentityMapConfig{Tenant: "acme", Provision: ProvisionNever, Invitations: true}), "provision: never"},
		// Loosens nothing: a stranger still may not make a working user.
		"any account, auto and active": {anyGoogle(AuthIdentityMapConfig{Tenant: "acme", Provision: ProvisionAuto, Invitations: true}),
			"allow_any_account"},
	} {
		if err := resolveAuth(oidcConfig(t, "", tc.g)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error naming %q", name, err, tc.want)
		}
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
