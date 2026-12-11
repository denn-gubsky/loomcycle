package config

import (
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// TestShortAuthSecrets_NamesEachHandSetSecretUnder32Characters pins ruling R10
// (A-7): a legacy token or a principal secret under 32 characters is named (by
// its variable, never its value) so boot and doctor can warn; a long one and
// an inert principal are not.
func TestShortAuthSecrets_NamesEachHandSetSecretUnder32Characters(t *testing.T) {
	c := &Config{}
	c.Env.AuthToken = "short-legacy-token"
	c.Principals = map[string]PrincipalDef{
		"bob":   {TokenEnv: "LOOMCYCLE_BOB_TOKEN"},
		"alice": {TokenEnv: "LOOMCYCLE_ALICE_TOKEN"},
		"carol": {TokenEnv: "LOOMCYCLE_CAROL_TOKEN"},
	}
	c.ResolvedPrincipals = []auth.DeclaredPrincipal{
		{Secret: "0123456789abcdef0123456789abcdef", Principal: auth.Principal{TokenDefID: "cfg:carol"}},
		{Secret: "bob-secret", Principal: auth.Principal{TokenDefID: "cfg:bob"}},
		{Secret: "alice", Principal: auth.Principal{TokenDefID: "cfg:alice"}},
	}
	want := []string{"LOOMCYCLE_AUTH_TOKEN", "principals.alice (LOOMCYCLE_ALICE_TOKEN)", "principals.bob (LOOMCYCLE_BOB_TOKEN)"}
	if got := c.ShortAuthSecrets(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ShortAuthSecrets = %q, want %q", got, want)
	}

	long := &Config{}
	long.Env.AuthToken = "0123456789abcdef0123456789abcdef"
	if got := long.ShortAuthSecrets(); len(got) != 0 {
		t.Fatalf("a 32-character token was reported: %q", got)
	}
	if got := (&Config{}).ShortAuthSecrets(); len(got) != 0 {
		t.Fatalf("open mode reported a secret: %q", got)
	}
}
