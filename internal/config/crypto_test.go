package config

import "testing"

// An unknown crypto_scopes value is refused at load, naming the value and every
// scope the loader accepts. Dropped silently instead, `crypto_scopes: [tennant]`
// would boot an agent the operator believes holds tenant keys and that holds
// none.
func TestLoad_CryptoScopes(t *testing.T) {
	signer := func(scopes string) string {
		return yamlDefaults + "agents: { signer: { model: claude-sonnet-4-6, tools: [Crypto], crypto_scopes: " + scopes + " } }\n"
	}
	refuseYAML(t, signer("[user, tennant]"), `"signer"`, "crypto_scopes[1]", `"tennant"`, "agent", "user", "tenant", "run")
	for scopes, want := range map[string]int{"[agent, user, tenant, run]": 4, `["-*"]`: 1} {
		if got := mustLoadYAML(t, signer(scopes)).Agents["signer"].CryptoScopes; len(got) != want {
			t.Errorf("crypto_scopes: %s reached the agent as %q", scopes, got)
		}
	}
}

func TestValidateCryptoScopes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		scopes []string
		want   string
	}{
		{"unset", nil, ""},
		{"every scope", []string{"agent", "user", "tenant", "run"}, ""},
		{"deny-all alone", []string{"-*"}, ""},
		{"unknown", []string{"global"}, `unknown scope "global"`},
		// A list that both grants and denies says two things.
		{"deny-all beside a scope", []string{"user", "-*"}, "must be the only entry"},
		{"empty string", []string{""}, "unknown scope"},
	} {
		t.Run(tc.name, func(t *testing.T) { wantRefusal(t, ValidateCryptoScopes(tc.scopes), tc.want) })
	}
}

// A yaml override that only grants crypto_scopes is the shape of an overlay
// meant to widen an existing agent, like the other grant-only declarations.
func TestLooksLikeAnOverrideOnly_CountsCryptoScopes(t *testing.T) {
	if !looksLikeAnOverrideOnly(AgentDef{CryptoScopes: []string{"user"}}) {
		t.Error("a crypto_scopes-only declaration was not recognised as an override")
	}
}

func TestCryptoConfig_PostQuantumDefaultsToWarnAndRefusesOtherValues(t *testing.T) {
	for src, want := range map[string]string{
		"":                                  PostQuantumWarn,
		"crypto: {}":                        PostQuantumWarn,
		"crypto: { post_quantum: allow }":   PostQuantumAllow,
		"crypto: { post_quantum: require }": PostQuantumRequire,
	} {
		if got := mustLoadYAML(t, yamlDefaults+src).Crypto.ResolvedPostQuantum(); got != want {
			t.Errorf("%q: %q, want %q", src, got, want)
		}
	}
	refuseYAML(t, yamlDefaults+"crypto: { post_quantum: required }", "crypto.post_quantum", "required")
	refuseYAML(t, yamlDefaults+"crypto: { postquantum: require }", `unknown key "postquantum"`)
}
