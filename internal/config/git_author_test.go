package config

import (
	"slices"
	"strings"
	"testing"
)

// RFC ID part A: absent, git.author is the operator mode, which commits as
// before; written, it reaches the config as written.
func TestGitAuthorConfig_AbsentIsOperatorAndWrittenIsKept(t *testing.T) {
	if got := mustLoadYAML(t, yamlDefaults).Git.Author.Resolved(); got.Mode != GitAuthorModeOperator || got.Domain != DefaultGitAuthorDomain || got.EmailGates != nil {
		t.Errorf("absent git.author resolves to %+v, want operator mode, domain %s, every gate", got, DefaultGitAuthorDomain)
	}
	cfg := mustLoadYAML(t, yamlDefaults+"git: { author: { mode: user, domain: people.example, email_gates: [sso, sso], deployment_label: home-lab-2 } }")
	got := cfg.Git.Author.Resolved()
	if got.Mode != GitAuthorModeUser || got.Domain != "people.example" || !slices.Equal(got.EmailGates, []string{"sso"}) || got.DeploymentLabel != "home-lab-2" {
		t.Errorf("written git.author resolves to %+v", got)
	}
	// A gate auth.gates does not declare is a warning, not an error: a gate
	// may be taken out for now and its identities stay in the store.
	if !warned(cfg, `git.author.email_gates: "sso"`) {
		t.Errorf("no warning for a gate auth.gates does not declare: %v", cfg.Warnings)
	}
}

// RFC IF: tenant_in_address is on unless written false (ruling Q2).
func TestGitAuthorConfig_TenantInAddressDefaultsOn(t *testing.T) {
	for author, want := range map[string]bool{"mode: user": true, "tenant_in_address: true": true, "tenant_in_address: false": false} {
		if got := mustLoadYAML(t, yamlDefaults+"git: { author: { "+author+" } }").Git.Author.Resolved().TenantInAddressOn(); got != want {
			t.Errorf("%q: tenant_in_address on = %v, want %v", author, got, want)
		}
	}
	if !mustLoadYAML(t, yamlDefaults).Git.Author.Resolved().TenantInAddressOn() {
		t.Error("with no git block tenant_in_address is off, want on")
	}
}

// A value that could not mean what it says fails the load, and so does a key
// the block does not have.
func TestGitAuthorConfig_Refuses(t *testing.T) {
	for _, tc := range []struct{ author, want string }{
		{"mode: person", `git.author.mode: "person"`},
		{"domain: Users.Example", `git.author.domain: "Users.Example"`},
		{`domain: "https://x.example"`, `git.author.domain: "https://x.example"`},
		{"email_gates: []", "git.author.email_gates: an empty list"},
		{"email_gates: [Bad Gate]", `git.author.email_gates: invalid gate name "Bad Gate"`},
		{"name: x", `unknown key "name"`},
		// RFC IF Q3c: deployment_label pins the shared tenant's label, so it
		// must be a label a tenant label could be: lower-case [a-z0-9-], 1 to
		// 63, no '-' at either end.
		{"deployment_label: Home", "git.author.deployment_label"},
		{"deployment_label: -lab", "git.author.deployment_label"},
		{"deployment_label: lab-", "git.author.deployment_label"},
		{"deployment_label: a_b", "git.author.deployment_label"},
		{"deployment_label: a.b", "git.author.deployment_label"},
		{"deployment_label: " + strings.Repeat("a", 64), "git.author.deployment_label"},
	} {
		t.Run(tc.author, func(t *testing.T) { refuseYAML(t, yamlDefaults+"git: { author: { "+tc.author+" } }", tc.want) })
	}
	refuseYAML(t, yamlDefaults+"git: { committer: {} }", `unknown key "committer"`)
}
