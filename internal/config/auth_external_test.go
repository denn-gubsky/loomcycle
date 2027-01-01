package config

import (
	"crypto/mldsa"
	"encoding/base64"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// The keys are read at the gate's own level, as the RFC writes them.
func TestResolveExternalGate_Loads(t *testing.T) {
	p := mustResolve(t, mustGateConfig(t, [3]string{"tg", "uncapped", "callback_url: 'https://gate.example/login', allowed_return_to: ['https://app.example/welcome'], " +
		"issued_token: { ttl: 2h, agents: [chat], surfaces: [speech, transcription], overrides: [interactive], rate: { per_minute: 6, burst: 10 }, max_active: 2 }, " +
		"on_removed: { unbind_after: 3d }, identity_map: { legacy_subject_prefix: telegram- }"}))
	g := p.Gates[0]
	if g.Kind != AuthGateKindExternal || g.Identity.Tenant != "acme" || g.Identity.LegacySubjectPrefix != "telegram-" {
		t.Errorf("gate = %+v", g)
	}
	if x := g.External; x.Key.Algorithm() != "EdDSA" || x.CallbackURL != "https://gate.example/login" || x.DiscoveryURL != "https://gate.example" || len(x.AllowedReturnTo) != 1 || !x.Interactive() ||
		x.TokenTTL != 2*time.Hour || x.MaxActive != 2 || x.Removal.UnbindAfter != 72*time.Hour || x.Removal.EraseAfter != 0 {
		t.Errorf("external = %+v", x)
	}
	if r := g.External.TokenRestrictions; len(r.Agents) != 1 || len(r.Surfaces) != 2 || r.Overrides == nil || r.Rate.PerMinute != 6 {
		t.Errorf("ceiling = %+v", r)
	}
}

func TestResolveExternalGate_TakesAnMLDSAPublicKey(t *testing.T) {
	k, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	pub, seed := base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes()), base64.RawURLEncoding.EncodeToString(k.Bytes())
	for _, tc := range []struct{ name, keys, want string }{
		{"public", "alg: ML-DSA-65", ""},
		{"private", "alg: ML-DSA-65, priv: " + seed, "private key"},
		{"no alg", "", "not a JWK"},
		{"another size", "alg: ML-DSA-87", "not a JWK"},
		{"another algorithm", "alg: ES256", "not a JWK"},
		{"for encryption", "alg: ML-DSA-65, use: enc", "not sig"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mustGateConfig(t, [3]string{"g", "external", "public_key: null"})
			g := c.Auth.Gates["g"]
			if err := yaml.Unmarshal([]byte("{ kty: AKP, pub: "+pub+", "+tc.keys+" }"), &g.External.PublicKey); err != nil {
				t.Fatal(err)
			}
			c.Auth.Gates["g"] = g
			err := resolveAuth(c)
			wantRefusal(t, err, tc.want)
			if err != nil {
				if strings.Contains(err.Error(), seed) {
					t.Errorf("the refusal quotes the private key: %v", err)
				}
			} else if alg := c.ResolvedAuth.Gates[0].External.Key.Algorithm(); alg != "ML-DSA-65" {
				t.Errorf("algorithm %q", alg)
			}
		})
	}
}

// A co-located gate's HMAC secret comes from the operator's env, and the
// name is denied from ${...} expansion like a principal's bearer.
func TestResolveExternalGate_HMACSecretComesFromTheOperatorsEnv(t *testing.T) {
	const change = "public_key: null, hmac_secret_env: LOOMCYCLE_TEST_GATE_HMAC"
	t.Setenv("LOOMCYCLE_TEST_GATE_HMAC", strings.Repeat("k", 40))
	if x := mustGate(t, "external", change).External; x.Key.Algorithm() != "HS256" || x.HMACSecretEnv != "LOOMCYCLE_TEST_GATE_HMAC" {
		t.Errorf("external = %+v", x)
	}
	if !envNameDenied("LOOMCYCLE_TEST_GATE_HMAC") {
		t.Error("the gate secret's env var stays interpolatable")
	}
	t.Setenv("LOOMCYCLE_TEST_GATE_HMAC", "short")
	_, err := resolveGate(t, "external", change)
	wantError(t, err, "32 bytes")
}

// One gate's key never verifies another gate's assertions (RFC FA §8.1). The
// gate's name is only a claim (iss), so two gates on one key would let either
// sign as the other: an untrusted bridge as a trusted, authoritative gate.
// Nor may the secret hold another credential: whoever has a principal's
// bearer or the identity provider's client secret could forge assertions.
func TestResolveExternalGate_AGateKeyIsThatGatesAlone(t *testing.T) {
	t.Setenv("LOOMCYCLE_TEST_GATE_A", strings.Repeat("a", 40))
	t.Setenv("LOOMCYCLE_TEST_GATE_B", strings.Repeat("a", 40))
	t.Setenv("LOOMCYCLE_TEST_GATE_C", strings.Repeat("c", 40))
	hmac := func(name, env string) [3]string {
		return [3]string{name, "external", "public_key: null, hmac_secret_env: LOOMCYCLE_TEST_GATE_" + env}
	}
	pub := func(name string) [3]string { return [3]string{name, "external", ""} }
	principal := map[string]PrincipalDef{"ops": {TokenEnv: "LOOMCYCLE_TEST_GATE_C"}}
	for _, tc := range []struct {
		name       string
		gates      [][3]string
		principals map[string]PrincipalDef
		want       string // "" loads
	}{
		{"distinct keys", [][3]string{hmac("tg", "A"), hmac("corp", "C"), pub("hr")}, nil, ""},
		{"one env, two gates", [][3]string{hmac("tg", "A"), hmac("corp", "A")}, nil, "same key"},
		{"one secret under two envs", [][3]string{hmac("tg", "A"), hmac("corp", "B")}, nil, "same key"},
		{"one public key, two gates", [][3]string{pub("tg"), pub("corp")}, nil, "same key"},
		{"a principal's token_env", [][3]string{hmac("tg", "C")}, principal, "another credential"},
		{"an OAuth client secret", [][3]string{hmac("tg", "C"), {"gh", "oauth", "client_secret_env: LOOMCYCLE_TEST_GATE_C"}}, nil, "another credential"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mustGateConfig(t, tc.gates...)
			c.Principals = tc.principals
			wantRefusal(t, resolveAuth(c), tc.want)
		})
	}
}

// An external gate's issued_token ceiling is required (RFC FZ Part D): a gate
// key that is stolen otherwise asks for tokens with its users' whole member
// reach. That reach loads only when written out as unrestricted, which keeps
// a lifetime, a rate and max_active in the mapping form (so moving a ceiling
// to unrestricted never drops its rate) and combines with nothing else.
func TestResolveExternalGate_IssuedTokenCeiling(t *testing.T) {
	for _, tc := range []struct{ issued, want string }{
		{"null", "issued_token: required"},
		{"{ ttl: 2h, max_active: 2 }", "limits nothing"},
		{"everything", "unrestricted"},
		{"{ ttl: 90d, agents: [chat] }", "issued_token.ttl"},
		{"{ surfaces: [speech] }", "surfaces applies only with agents"},
		{"{ agents: [chat], surfaces: [chat] }", "not a surface"},
		{"{ unrestricted: true, agents: [chat] }", "unrestricted"},
		{"{ unrestricted: true, overrides: [] }", "unrestricted"},
		// surfaces is a grant to a token confined to agents; an unrestricted
		// one is not confined and reaches the speech routes already.
		{"{ unrestricted: true, surfaces: [speech] }", "unrestricted"},
	} {
		t.Run(tc.issued, func(t *testing.T) {
			_, err := resolveGate(t, "uncapped", "issued_token: "+tc.issued)
			wantError(t, err, tc.want)
		})
	}

	// Each form reads the same after a re-marshal (a layer merge, a reload
	// diff).
	for _, tc := range []struct {
		issued string
		ttl    time.Duration
		max    int
		want   string // agents, surfaces, overrides, rate per minute
	}{
		{"unrestricted", DefaultNewUserTokenTTL, 0, "[] [] false 0"},
		{"{ unrestricted: true, ttl: 2h, rate: { per_minute: 6, burst: 10 }, max_active: 3 }", 2 * time.Hour, 3, "[] [] false 6"},
		{"{ agents: [chat], overrides: [interactive], surfaces: [speech] }", DefaultNewUserTokenTTL, 0, "[chat] [speech] true 0"},
	} {
		t.Run(tc.issued, func(t *testing.T) {
			c := mustGateConfig(t, [3]string{"g", "uncapped", "issued_token: " + tc.issued})
			first := mustResolve(t, c).Gates[0].External
			raw, err := yaml.Marshal(c.Auth)
			if err != nil {
				t.Fatal(err)
			}
			c.Auth = AuthConfig{}
			if err := yaml.Unmarshal(raw, &c.Auth); err != nil {
				t.Fatal(err)
			}
			for _, x := range []*AuthExternalGate{first, mustResolve(t, c).Gates[0].External} {
				r, perMinute := x.TokenRestrictions, 0
				if r.Rate != nil {
					perMinute = r.Rate.PerMinute
				}
				if got := fmt.Sprint(r.Agents, " ", r.Surfaces, " ", r.Overrides != nil, " ", perMinute); got != tc.want || x.TokenTTL != tc.ttl || x.MaxActive != tc.max {
					t.Errorf("ceiling %s, ttl %s, max %d\n%s", got, x.TokenTTL, x.MaxActive, raw)
				}
			}
		})
	}
}

// same_subject_as (RFC HD) links a trusted external gate "teams" to the Entra
// gate "entra" keyed on oid. A pairing that could join two people is refused.
func TestResolveAuth_SameSubjectAs(t *testing.T) {
	pair := func(t *testing.T, entra, teams string) error {
		c := mustGateConfig(t, [3]string{"entra", "entra", "identity_map: { subject: oid, provision: known }"},
			[3]string{"teams", "external", "trusted: true, identity_map: { same_subject_as: entra, provision: known }"})
		changeGate(t, c, "entra", entra)
		changeGate(t, c, "teams", teams)
		err := resolveAuth(c)
		if err == nil && c.ResolvedAuth.Gates[1].Identity.SameSubjectAs != "entra" {
			t.Errorf("teams = %+v", c.ResolvedAuth.Gates[1])
		}
		return err
	}
	for _, tc := range []struct{ name, entra, teams, want string }{
		{"the pair", "", "", ""},
		{"beside a legacy prefix (D3)", "", "identity_map: { legacy_subject_prefix: teams- }", ""},
		{"untrusted gate", "", "trusted: false", "needs trusted: true"},
		{"named gate keys on sub", "identity_map: { subject: '' }", "", "subject: oid"},
		{"named gate admits several directories", "allowed_tids: [" + entraTID1 + ", " + entraTID2 + "]", "", "exactly one"},
		{"no such gate", "", "identity_map: { same_subject_as: nope }", `no gate named "nope"`},
		{"names itself", "", "identity_map: { same_subject_as: teams }", "this gate itself"},
		{"another tenant", "identity_map: { tenant: other }", "", "same single tenant"},
		{"bad name", "", "identity_map: { same_subject_as: En Tra }", "not a gate name"},
		{"tenant by claim", "", "identity_map: { tenant: '', tenant_claim: tid, allowed_tenants: { x: acme } }", "single tenant"},
	} {
		t.Run(tc.name, func(t *testing.T) { wantRefusal(t, pair(t, tc.entra, tc.teams), tc.want) })
	}
}

// RFC HD D1 (revised after review): unlinking on a revoke is the operator's
// opt-in per external gate, never the default.
func TestResolveExternalGate_OnRevokeUnlinkIsOptIn(t *testing.T) {
	got := []bool{mustGate(t, "external", "").External.UnlinkOnRevoke, mustGate(t, "external", "on_revoke: unlink").External.UnlinkOnRevoke}
	if !reflect.DeepEqual(got, []bool{false, true}) {
		t.Errorf("unlink on revoke = %v, want off by default, on when written", got)
	}
}
