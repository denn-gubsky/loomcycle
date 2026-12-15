package config

import (
	"errors"
	"fmt"
	"reflect"
	"slices"

	"gopkg.in/yaml.v3"
)

// GitConfig is `git`: operator policy for the commits the Git tool and git
// workspaces make (RFC ID). The hosts, push and the operator's own name stay
// in the environment (LOOMCYCLE_GIT_*); new policy goes in yaml
// (docs/SETTINGS_MIGRATION.md §1).
type GitConfig struct {
	Author GitAuthorConfig `yaml:"author,omitempty"`
}

// GitAuthorConfig is `git.author`: who a commit made for a person names as
// its author (RFC ID part A).
type GitAuthorConfig struct {
	// Mode is operator (the default: the author and committer are the
	// operator's identity, or the agent's) or user (a run that acts for a
	// user, and may use that user's scope, commits with the user as author;
	// the committer stays the operator's or the agent's).
	Mode string `yaml:"mode,omitempty"`
	// Domain is the domain of the address a person with no verified address
	// commits under: <subject>@<tenant-label>.users.<domain>, or
	// <subject>@users.<domain> with TenantInAddress false. Default
	// loomcycle.invalid.
	Domain string `yaml:"domain,omitempty"`
	// TenantInAddress puts the tenant in that fallback address (RFC IF), so
	// two tenants' people with one subject never share an address on a
	// forge the tenants share. A pointer because the default is true: only
	// an explicit false keeps the address without the tenant.
	TenantInAddress *bool `yaml:"tenant_in_address,omitempty"`
	// DeploymentLabel pins the label the shared tenant "" gets in that
	// address (RFC IF Q3c), in place of the one derived from the stored
	// deployment id. A DNS label: lower-case letters, digits and '-', 1 to
	// 63, no leading or trailing '-'. Unset: the stored id's label.
	DeploymentLabel string `yaml:"deployment_label,omitempty"`
	// EmailGates are the sign-in gates whose verified address may enter a
	// commit. Unset: every gate. Each gate decides what "verified" means, so
	// an operator lists only the gates it trusts for this.
	EmailGates []string `yaml:"email_gates,omitempty"`
}

// The git.author modes.
const (
	GitAuthorModeOperator = "operator"
	GitAuthorModeUser     = "user"
)

// DefaultGitAuthorDomain is git.author.domain's default: an address under it
// can never be delivered (RFC 2606).
const DefaultGitAuthorDomain = "loomcycle.invalid"

// TenantInAddressOn reports git.author.tenant_in_address: true unless set
// false.
func (a GitAuthorConfig) TenantInAddressOn() bool {
	return a.TenantInAddress == nil || *a.TenantInAddress
}

// Resolved is the block with its defaults filled in and email_gates without
// repeats. EmailGates stays nil when unset: nil is every gate.
func (a GitAuthorConfig) Resolved() GitAuthorConfig {
	if a.Mode == "" {
		a.Mode = GitAuthorModeOperator
	}
	if a.Domain == "" {
		a.Domain = DefaultGitAuthorDomain
	}
	if a.EmailGates != nil {
		gates := make([]string, 0, len(a.EmailGates))
		for _, g := range a.EmailGates {
			if !slices.Contains(gates, g) {
				gates = append(gates, g)
			}
		}
		a.EmailGates = gates
	}
	return a
}

func (g *GitConfig) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "git", nil, reflect.TypeOf(*g)); err != nil {
		return err
	}
	type plain GitConfig
	return n.Decode((*plain)(g))
}

func (a *GitAuthorConfig) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "git.author", nil, reflect.TypeOf(*a)); err != nil {
		return err
	}
	type plain GitAuthorConfig
	return n.Decode((*plain)(a))
}

// validateGitAuthor checks git.author. It runs after the gates resolve: a
// gate auth.gates does not declare is a warning, as for an app client's
// allowed_gates, since a gate taken out for now keeps its identities.
func validateGitAuthor(c *Config) error {
	a := c.Git.Author
	switch a.Mode {
	case "", GitAuthorModeOperator, GitAuthorModeUser:
	default:
		return fmt.Errorf("git.author.mode: %q is not operator or user", a.Mode)
	}
	if a.Domain != "" && !validBareHost(a.Domain) {
		return fmt.Errorf("git.author.domain: %q is not a bare domain name (lowercase, no scheme, port or path)", a.Domain)
	}
	if a.DeploymentLabel != "" && !validDNSLabel(a.DeploymentLabel) {
		return fmt.Errorf("git.author.deployment_label: %q is not a DNS label (lower-case letters, digits and -, 1 to 63, no leading or trailing -)", a.DeploymentLabel)
	}
	if a.EmailGates == nil {
		return nil
	}
	if len(a.EmailGates) == 0 {
		return errors.New("git.author.email_gates: an empty list is refused; omit it to trust every gate's verified address")
	}
	for _, g := range a.EmailGates {
		if !authGateNameRE.MatchString(g) {
			return fmt.Errorf("git.author.email_gates: invalid gate name %q (lowercase letters, digits, - and _, at most 32)", g)
		}
		if !slices.ContainsFunc(c.ResolvedAuth.Gates, func(ag AuthGate) bool { return ag.Name == g }) {
			w := fmt.Sprintf("git.author.email_gates: %q names no gate in auth.gates, so no address from it can enter a commit", g)
			if !slices.Contains(c.Warnings, w) {
				c.Warnings = append(c.Warnings, w)
			}
		}
	}
	return nil
}

// validDNSLabel reports whether s is a label as a tenant label is built:
// lower-case [a-z0-9-], 1 to 63, no leading or trailing '-'.
func validDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}
