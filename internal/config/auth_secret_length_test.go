package config

import (
	"reflect"
	"strings"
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

// A short hand-set secret stops the boot only where others can reach the
// listener and the operator has not opted in, and the refusal names the
// variable, never the value.
func TestShortSecretRefusal_OnlyOnAPublicListenerWithoutOptIn(t *testing.T) {
	const short, long = "guess-me", "0123456789abcdef0123456789abcdef"
	cases := []struct {
		name string
		env  Env
		want bool
	}{
		{"short, public", Env{AuthToken: short, ListenAddr: "0.0.0.0:8787"}, true},
		{"short, public gRPC only", Env{AuthToken: short, ListenAddr: "127.0.0.1:8787", GrpcAddr: ":8788"}, true},
		{"short, loopback", Env{AuthToken: short, ListenAddr: "127.0.0.1:8787"}, false},
		{"short, opted in", Env{AuthToken: short, ListenAddr: "0.0.0.0:8787", AllowShortSecrets: true}, false},
		{"32 characters, public", Env{AuthToken: long, ListenAddr: "0.0.0.0:8787"}, false},
		{"no hand-set secret", Env{ListenAddr: "0.0.0.0:8787"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := (&Config{Env: tc.env}).ShortSecretRefusal()
			if (err != nil) != tc.want {
				t.Fatalf("ShortSecretRefusal = %v, want refused=%v", err, tc.want)
			}
			if err == nil {
				return
			}
			for _, w := range []string{"LOOMCYCLE_AUTH_TOKEN", "LOOMCYCLE_ALLOW_SHORT_SECRETS=1"} {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the refusal does not name %s: %v", w, err)
				}
			}
			if strings.Contains(err.Error(), short) {
				t.Errorf("the refusal shows the secret: %v", err)
			}
		})
	}
}
