package config

import (
	"slices"
	"strings"
	"testing"
)

// RFC ID part C step 2: a declared client opts in to OpenID Connect.

func TestAuthClients_AnOIDCClientCarriesItsGroupsAndEmailGates(t *testing.T) {
	c, err := loadYAMLString(t, `
auth:
  clients:
    forge:
      kind: public
      oidc: true
      oidc_groups: true
      oidc_email_gates: [entra, entra, people]
      oidc_fallback_email: true
      oidc_id_token_alg: ML-DSA-65
      redirect_uris: [https://forge.example/cb]
    board:
      kind: public
      redirect_uris: [https://board.example/cb]
`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	forge, _ := c.ResolvedAuth.Client("forge")
	if !forge.OIDC || !forge.OIDCGroups || !forge.OIDCFallbackEmail || !forge.OIDCMLDSA || !slices.Equal(forge.OIDCEmailGates, []string{"entra", "people"}) {
		t.Fatalf("forge = %+v", forge)
	}
	board, _ := c.ResolvedAuth.Client("board")
	if board.OIDC || board.OIDCGroups || board.OIDCEmailGates != nil || board.OIDCFallbackEmail || board.OIDCMLDSA {
		t.Fatalf("board is not an OIDC client: %+v", board)
	}
}

func TestAuthClients_RefusesOIDCSettingsThatDecideNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		cc   AuthClientConfig
		want string
	}{
		"groups without oidc":      {AuthClientConfig{OIDCGroups: true}, "oidc_groups: needs oidc: true"},
		"email gates without oidc": {AuthClientConfig{OIDCEmailGates: []string{"entra"}}, "oidc_email_gates: needs oidc: true"},
		"alg without oidc":         {AuthClientConfig{OIDCIDTokenAlg: "ES256"}, "oidc_id_token_alg: needs oidc: true"},
		"another alg":              {AuthClientConfig{OIDC: true, OIDCIDTokenAlg: "ML-DSA-87"}, "is not ES256 or ML-DSA-65"},
		"fallback without oidc":    {AuthClientConfig{OIDCFallbackEmail: true}, "oidc_fallback_email: needs oidc: true"},
		"empty email gates":        {AuthClientConfig{OIDC: true, OIDCEmailGates: []string{}}, "an empty list"},
		"bad gate name":            {AuthClientConfig{OIDC: true, OIDCEmailGates: []string{"Not A Gate"}}, "invalid gate name"},
	} {
		tc.cc.Kind, tc.cc.RedirectURIs = "public", []string{"https://a.example/cb"}
		if _, err := ResolveAppClient("client", "forge", tc.cc); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
