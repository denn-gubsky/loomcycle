package config

import (
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// The store-backed audit stream is required exactly where someone other than
// the single operator will ask who did what: a gate, strict mode, an ACL
// mode other than compat, or more than one principal.
func TestAuditStoreRequired_FollowsThePosture(t *testing.T) {
	gate := []AuthGate{{Name: "paste", Kind: AuthGateKindToken}}
	one := []auth.DeclaredPrincipal{{Secret: "a", Principal: auth.Principal{TenantID: "acme", Subject: "alice"}}}
	two := append(one, auth.DeclaredPrincipal{Secret: "b", Principal: auth.Principal{TenantID: "globex", Subject: "bob"}})
	for name, tc := range map[string]struct {
		c    Config
		want bool
	}{
		"single operator":          {Config{}, false},
		"compat ACL":               {Config{Env: Env{ACLMode: "compat"}}, false},
		"a gate":                   {Config{ResolvedAuth: AuthPolicy{Gates: gate}}, true},
		"strict":                   {Config{ResolvedAuth: AuthPolicy{Mode: AuthModeStrict}}, true},
		"shadow ACL":               {Config{Env: Env{ACLMode: "shadow"}}, true},
		"enforce ACL":              {Config{Env: Env{ACLMode: " Enforce "}}, true},
		"asked for, alone":         {Config{Env: Env{AuditStore: true}}, false},
		"one principal":            {Config{ResolvedPrincipals: one}, false},
		"legacy token":             {Config{Env: Env{AuthToken: "legacy"}}, false},
		"two principals":           {Config{ResolvedPrincipals: two}, true},
		"legacy and one principal": {Config{Env: Env{AuthToken: "legacy"}, ResolvedPrincipals: one}, true},
	} {
		if got := tc.c.AuditStoreRequired(); got != tc.want {
			t.Errorf("%s: AuditStoreRequired = %v, want %v", name, got, tc.want)
		}
	}
	if c := (Config{Env: Env{AuditStore: true}}); !c.AuditStoreEnabled() {
		t.Error("LOOMCYCLE_AUDIT_STORE=1 alone: AuditStoreEnabled = false")
	}
	// Live operator tokens in the store count as principals at boot.
	if c := (Config{Env: Env{AuthToken: "legacy"}}); !c.AuditStoreRequiredWith(1) || c.AuditStoreRequiredWith(0) {
		t.Error("the legacy token and one stored operator token: want the stream required, and not without the token")
	}
}

// erase_after needs a durable record of the erasure; with a gate configured
// the store-backed stream is that record, so no audit file is needed.
func TestResolveRemoval_EraseAfterAcceptsTheStoreStream(t *testing.T) {
	c := removalCfg(AuthOnRemovedConfig{EraseAfter: "30d"}, "")
	c.Auth.Gates = map[string]AuthGateConfig{"paste": {Kind: AuthGateKindToken}}
	if err := resolveAuth(c); err != nil {
		t.Fatalf("erase_after with a gate (the stream on): %v", err)
	}
	c = removalCfg(AuthOnRemovedConfig{EraseAfter: "30d"}, "")
	c.Env.AuditStore = true
	if err := resolveAuth(c); err != nil {
		t.Fatalf("erase_after with LOOMCYCLE_AUDIT_STORE=1: %v", err)
	}
}

const onePrincipal = "principals:\n  alice: { tenant: acme, subject: alice, scopes: [runs:read], token_env: LOOMCYCLE_ALICE_TOKEN }\n"

const twoPrincipals = onePrincipal + "  bob: { tenant: globex, subject: bob, scopes: [runs:read], token_env: LOOMCYCLE_BOB_TOKEN }\n"

// A deployment whose posture turns the audit stream on, or that asks for
// audit retention, needs LOOMCYCLE_SECRET_KEY to sign the chain; config load
// says so (so `loomcycle validate` does), as it does for a password gate.
func TestValidate_TheAuditStreamNeedsTheSecretKey(t *testing.T) {
	const (
		key   = "LOOMCYCLE_SECRET_KEY"
		gate  = "auth: { gates: { paste: { kind: token } } }\n"
		alice = "LOOMCYCLE_ALICE_TOKEN=alice-secret-0123456789"
		k32   = key + "=MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	)
	for _, tc := range []struct {
		name, yaml string
		env        []string
		want       string // "" loads
	}{
		{"a gate", gate, nil, key},
		{"strict mode", "auth: { mode: strict, gates: { paste: { kind: token } } }\n", nil, key},
		{"an enforcing ACL", "", []string{"LOOMCYCLE_ACL=enforce"}, key},
		{"asked for", "", []string{"LOOMCYCLE_AUDIT_STORE=1"}, key},
		{"retention", "", []string{"LOOMCYCLE_AUDIT_RETENTION_DAYS=30"}, "LOOMCYCLE_AUDIT_RETENTION_DAYS"},
		{"two principals", twoPrincipals, []string{alice, "LOOMCYCLE_BOB_TOKEN=bob-secret-0123456789"}, "more than one principal"},
		{"a principal and the legacy token", onePrincipal, []string{alice, "LOOMCYCLE_AUTH_TOKEN=legacy-secret-0123456789"}, key},
		{"one principal", onePrincipal, []string{alice}, ""},
		{"single operator", "", nil, ""},
		{"a gate and a key", gate, []string{k32}, ""},
		{"retention with a key", "", []string{"LOOMCYCLE_AUDIT_RETENTION_DAYS=30", k32}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"LOOMCYCLE_AUTH_MODE", "LOOMCYCLE_ACL", "LOOMCYCLE_AUDIT_STORE", "LOOMCYCLE_AUTH_TOKEN",
				"LOOMCYCLE_AUDIT_RETENTION_DAYS", key, "LOOMCYCLE_SECRET_KEY_PREVIOUS"} {
				t.Setenv(k, "")
			}
			for _, kv := range tc.env {
				k, v, _ := strings.Cut(kv, "=")
				t.Setenv(k, v)
			}
			_, err := loadYAMLString(t, tc.yaml)
			wantRefusal(t, err, tc.want)
		})
	}
}
