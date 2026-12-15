package config

import (
	"slices"
	"strings"
	"testing"
)

// RFC ID part A: absent, git.author is the operator mode, which commits as
// before; written, it reaches the config as written.
func TestGitAuthorConfig_AbsentIsOperatorAndWrittenIsKept(t *testing.T) {
	cfg, err := loadYAMLString(t, workspaceYAMLHead)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Git.Author.Resolved(); got.Mode != GitAuthorModeOperator || got.Domain != DefaultGitAuthorDomain || got.EmailGates != nil {
		t.Errorf("absent git.author resolves to %+v, want operator mode, domain %s, every gate", got, DefaultGitAuthorDomain)
	}
	cfg, err = loadYAMLString(t, workspaceYAMLHead+"git:\n  author:\n    mode: user\n    domain: people.example\n    email_gates: [sso, sso]\n")
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Git.Author.Resolved()
	if got.Mode != GitAuthorModeUser || got.Domain != "people.example" || !slices.Equal(got.EmailGates, []string{"sso"}) {
		t.Errorf("written git.author resolves to %+v", got)
	}
	// A gate auth.gates does not declare is a warning, not an error: a gate
	// may be taken out for now and its identities stay in the store.
	if !slices.ContainsFunc(cfg.Warnings, func(w string) bool { return strings.Contains(w, `git.author.email_gates: "sso"`) }) {
		t.Errorf("no warning for a gate auth.gates does not declare: %v", cfg.Warnings)
	}
}

// A mode, domain or gate name that could not mean what it says fails the
// load, and so does a key the block does not have.
func TestGitAuthorConfig_RefusesBadValuesAndUnknownKeys(t *testing.T) {
	for _, tc := range []struct{ yaml, want string }{
		{"git:\n  author:\n    mode: person\n", `git.author.mode: "person"`},
		{"git:\n  author:\n    domain: Users.Example\n", `git.author.domain: "Users.Example"`},
		{"git:\n  author:\n    domain: https://x.example\n", `git.author.domain`},
		{"git:\n  author:\n    email_gates: []\n", "git.author.email_gates: an empty list"},
		{"git:\n  author:\n    email_gates: [Bad Gate]\n", `git.author.email_gates: invalid gate name "Bad Gate"`},
		{"git:\n  author:\n    name: x\n", `unknown key "name"`},
		{"git:\n  committer: {}\n", `unknown key "committer"`},
	} {
		_, err := loadYAMLString(t, workspaceYAMLHead+tc.yaml)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to contain %q", tc.yaml, err, tc.want)
		}
	}
}

// RFC IF: tenant_in_address is on unless written false (ruling Q2), so an
// absent key and an explicit true read the same and only false turns it off.
func TestGitAuthorConfig_TenantInAddressDefaultsOn(t *testing.T) {
	for yaml, want := range map[string]bool{
		"":                                  true,
		"git:\n  author:\n    mode: user\n": true,
		"git:\n  author:\n    tenant_in_address: true\n":  true,
		"git:\n  author:\n    tenant_in_address: false\n": false,
	} {
		cfg, err := loadYAMLString(t, workspaceYAMLHead+yaml)
		if err != nil {
			t.Fatalf("%q: %v", yaml, err)
		}
		if got := cfg.Git.Author.Resolved().TenantInAddressOn(); got != want {
			t.Errorf("%q: tenant_in_address on = %v, want %v", yaml, got, want)
		}
	}
}

// RFC IF Q3c: deployment_label pins the shared tenant's label, so it must be
// a label a tenant label could be: lower-case [a-z0-9-], 1 to 63, no '-' at
// either end. A good one reaches the config as written.
func TestGitAuthorConfig_DeploymentLabelMustBeADNSLabel(t *testing.T) {
	cfg, err := loadYAMLString(t, workspaceYAMLHead+"git:\n  author:\n    deployment_label: home-lab-2\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Git.Author.Resolved().DeploymentLabel; got != "home-lab-2" {
		t.Errorf("deployment_label = %q, want home-lab-2", got)
	}
	for _, bad := range []string{"Home", "-lab", "lab-", "a_b", "a.b", strings.Repeat("a", 64)} {
		_, err := loadYAMLString(t, workspaceYAMLHead+"git:\n  author:\n    deployment_label: "+bad+"\n")
		if err == nil || !strings.Contains(err.Error(), "git.author.deployment_label") {
			t.Errorf("%q: err = %v, want a git.author.deployment_label refusal", bad, err)
		}
	}
}
