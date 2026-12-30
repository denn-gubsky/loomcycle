package config

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// RFC JK: one OIDC gate that sends people to different tenants.
//
//	identity_map:
//	  tenants: [staff, customer-a, customer-b]
//	  rules:
//	    - { claim: hd, equals: example.com, tenant: staff, provision: auto }
//	  invitations: true
//	  otherwise: refuse                  # or { tenant: lobby }
//
// A claim rule owns its accounts: it is asked before an account's link and
// before an invitation, so no other tenant's operator can take one by inviting
// it first. A stranger no rule names is refused, or waits for approval.

// workspaceDomainClaim is Google's statement of the Workspace an account
// belongs to.
const workspaceDomainClaim = "hd"

// maxAdoptLinks bounds the older gates one sign-in may ask.
const maxAdoptLinks = 20

// AuthTenantRuleConfig is one entry of identity_map.rules.
type AuthTenantRuleConfig struct {
	// Claim and Equals are compared exactly with the signed claim.
	Claim  string `yaml:"claim"`
	Equals string `yaml:"equals"`
	// Tenant is one of identity_map.tenants.
	Tenant    string             `yaml:"tenant"`
	Provision string             `yaml:"provision,omitempty"`
	NewUser   *AuthNewUserConfig `yaml:"new_user,omitempty"`
}

// UnmarshalYAML refuses a key a rule does not take: a misspelled one would
// leave the rule at a default nobody chose.
func (r *AuthTenantRuleConfig) UnmarshalYAML(n *yaml.Node) error {
	if err := strictInlineKeys(n, "identity_map.rules entry", reflect.TypeOf(*r)); err != nil {
		return err
	}
	type plain AuthTenantRuleConfig
	return n.Decode((*plain)(r))
}

// AuthOtherwiseConfig is identity_map.otherwise: the word refuse, or the
// tenant where people no rule knows wait for approval.
type AuthOtherwiseConfig struct {
	Tenant string `yaml:"tenant"`
}

// UnmarshalYAML takes `refuse` or `{ tenant: <id> }`.
func (o *AuthOtherwiseConfig) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		if strings.TrimSpace(n.Value) == "refuse" {
			*o = AuthOtherwiseConfig{}
			return nil
		}
	case yaml.MappingNode:
		if err := strictInlineKeys(n, "identity_map.otherwise", reflect.TypeOf(*o)); err != nil {
			return err
		}
		type plain AuthOtherwiseConfig
		if err := n.Decode((*plain)(o)); err != nil {
			return err
		}
		if strings.TrimSpace(o.Tenant) != "" {
			return nil
		}
	}
	return errors.New("identity_map.otherwise: want refuse, or { tenant: <id> }")
}

// AuthTenantRule is a validated claim rule.
type AuthTenantRule struct {
	Claim     string
	Equals    string
	Tenant    string
	Provision string
	NewUser   AuthNewUser
}

// SeveralTenants reports whether the map chooses among tenants by rules.
func (m *AuthIdentityMap) SeveralTenants() bool { return m != nil && len(m.Tenants) > 0 }

// ForRule is the map as it applies to an account rule r owns: one tenant, with
// the rule's own provisioning.
func (m *AuthIdentityMap) ForRule(r AuthTenantRule) *AuthIdentityMap {
	return m.forTenant(r.Tenant, r.Provision, r.NewUser)
}

// ForOtherwise is the map as it applies to an account no rule, link or
// invitation knows. ok is false when such an account is refused.
func (m *AuthIdentityMap) ForOtherwise() (*AuthIdentityMap, bool) {
	if m.OtherwiseTenant == "" {
		return nil, false
	}
	nu := m.NewUser
	nu.Status = UserStatusPending
	return m.forTenant(m.OtherwiseTenant, ProvisionAuto, nu), true
}

// ForLinked is the map as it applies to an account linked in tenant already.
func (m *AuthIdentityMap) ForLinked(tenant string) *AuthIdentityMap {
	return m.forTenant(tenant, ProvisionNever, m.NewUser)
}

func (m *AuthIdentityMap) forTenant(tenant, provision string, nu AuthNewUser) *AuthIdentityMap {
	out := *m
	out.Tenants, out.Rules, out.OtherwiseTenant = nil, nil, ""
	out.Tenant, out.Provision, out.NewUser = tenant, provision, nu
	return &out
}

// RuleNames reports whether a claim rule sends accounts to tenant.
func (m *AuthIdentityMap) RuleNames(tenant string) bool {
	return m != nil && slices.ContainsFunc(m.Rules, func(r AuthTenantRule) bool { return r.Tenant == tenant })
}

// NewUsersWait reports whether the gate makes new users of tenant wait for
// approval, by any of the ways it makes them.
func (m *AuthIdentityMap) NewUsersWait(tenant string) bool {
	if m == nil {
		return false
	}
	return m.NewUser.Status == UserStatusPending || (m.OtherwiseTenant != "" && m.OtherwiseTenant == tenant) ||
		slices.ContainsFunc(m.Rules, func(r AuthTenantRule) bool {
			return r.Tenant == tenant && r.NewUser.Status == UserStatusPending
		})
}

// InvitableDomain reports whether an address of domain may be invited into
// tenant: an organisation's domain belongs to the tenant its hd rule names.
func (m *AuthIdentityMap) InvitableDomain(domain, tenant string) bool {
	if m == nil {
		return false
	}
	for _, r := range m.Rules {
		if r.Claim == workspaceDomainClaim && r.Equals == domain {
			return r.Tenant == tenant
		}
	}
	return true
}

// resolveTenantRules fills out from tenants, rules and otherwise.
func resolveTenantRules(where string, m *AuthIdentityMapConfig, floor AuthNewUser, trusted bool, out *AuthIdentityMap) error {
	for _, k := range []struct {
		key string
		set bool
	}{
		{"tenant", m.Tenant != ""},
		{"tenant_claim", m.TenantClaim != ""},
		{"allowed_tenants", len(m.AllowedTenants) > 0},
		{"provision", m.Provision != ""},
		{"new_user", m.NewUser != nil},
		{"groups", m.Groups != nil},
	} {
		if k.set {
			return fmt.Errorf("%s: %s does not apply together with tenants (provision and new_user go on each rule)", where, k.key)
		}
	}
	if len(m.Tenants) > maxIdentityMapEntries || len(m.Rules) > maxIdentityMapEntries {
		return fmt.Errorf("%s: at most %d tenants and as many rules", where, maxIdentityMapEntries)
	}
	for _, t := range m.Tenants {
		t = strings.TrimSpace(t)
		if !validIdentityTenant(t) {
			return fmt.Errorf("%s.tenants: %q is not a tenant id (letters, digits, - and _, at most 64)", where, t)
		}
		if slices.Contains(out.Tenants, t) {
			return fmt.Errorf("%s.tenants: %q is listed twice", where, t)
		}
		out.Tenants = append(out.Tenants, t)
	}
	listed := func(at, t string) error {
		if !slices.Contains(out.Tenants, t) {
			return fmt.Errorf("%s: tenant %q is not one of %s.tenants", at, t, where)
		}
		return nil
	}
	for i, rc := range m.Rules {
		at := fmt.Sprintf("%s.rules[%d]", where, i)
		r, err := resolveTenantRule(at, rc, floor, trusted)
		if err != nil {
			return err
		}
		if err := listed(at, r.Tenant); err != nil {
			return err
		}
		if slices.ContainsFunc(out.Rules, func(o AuthTenantRule) bool { return o.Claim == r.Claim && o.Equals == r.Equals }) {
			return fmt.Errorf("%s: an earlier rule has the same claim and value", at)
		}
		out.Rules = append(out.Rules, r)
	}
	if m.Otherwise != nil && m.Otherwise.Tenant != "" {
		out.OtherwiseTenant = strings.TrimSpace(m.Otherwise.Tenant)
		if err := listed(where+".otherwise", out.OtherwiseTenant); err != nil {
			return err
		}
	}
	if len(m.AdoptLinks) > maxAdoptLinks {
		return fmt.Errorf("%s.adopt_links: at most %d gates", where, maxAdoptLinks)
	}
	for _, n := range m.AdoptLinks {
		n = strings.TrimSpace(n)
		if slices.Contains(out.AdoptLinks, n) {
			return fmt.Errorf("%s.adopt_links: %q is listed twice", where, n)
		}
		out.AdoptLinks = append(out.AdoptLinks, n)
	}
	// What a user starts with where no rule says otherwise.
	out.NewUser = floor
	return nil
}

func resolveTenantRule(at string, rc AuthTenantRuleConfig, floor AuthNewUser, trusted bool) (AuthTenantRule, error) {
	r := AuthTenantRule{Claim: strings.TrimSpace(rc.Claim), Equals: strings.TrimSpace(rc.Equals), Tenant: strings.TrimSpace(rc.Tenant)}
	switch {
	case r.Claim == EmailDomainClaim:
		return r, fmt.Errorf("%s.claim: the domain of an address does not say who controls the account; "+
			"use a claim the provider signs about it (hd on Google)", at)
	case !identityClaimRE.MatchString(r.Claim):
		return r, fmt.Errorf("%s.claim: %q is not a claim name", at, r.Claim)
	case r.Equals == "":
		return r, fmt.Errorf("%s.equals: required, the one value the claim must have", at)
	}
	if r.Claim == workspaceDomainClaim {
		// Google sends it in lower case, and the comparison is exact.
		r.Equals = strings.ToLower(r.Equals)
		if !domainRE.MatchString(r.Equals) {
			return r, fmt.Errorf("%s.equals: %q is not a domain", at, rc.Equals)
		}
	}
	switch p := strings.TrimSpace(rc.Provision); p {
	case "":
		r.Provision = ProvisionKnown
	case ProvisionNever, ProvisionKnown, ProvisionAuto:
		r.Provision = p
	default:
		return r, fmt.Errorf("%s.provision: %q (want never, known or auto)", at, p)
	}
	if rc.NewUser != nil && rc.NewUser.TokenTTL != "" {
		return r, fmt.Errorf("%s.new_user.token_ttl: does not apply to a rule; set auth.lifecycle.new_user.token_ttl", at)
	}
	nu, err := mergeNewUser(at+".new_user", floor, rc.NewUser)
	if err != nil {
		return r, err
	}
	if what := raisesFloor(nu, floor); what != "" && !trusted {
		return r, fmt.Errorf("%s.new_user: %s goes beyond auth.lifecycle.new_user and needs trusted: true on the gate", at, what)
	}
	r.NewUser = nu
	return r, nil
}

// checkTenantRules checks the rules against the gate's kind and preset.
func checkTenantRules(gate, kind, preset string, m *AuthIdentityMapConfig) error {
	where := "auth.gates." + gate + ".identity_map"
	if len(m.Tenants) == 0 {
		if len(m.Rules) > 0 || m.Otherwise != nil || len(m.AdoptLinks) > 0 {
			return fmt.Errorf("%s: rules, otherwise and adopt_links apply only with tenants", where)
		}
		return nil
	}
	if kind != AuthGateKindOIDC {
		return fmt.Errorf("%s.tenants: applies only to kind: oidc", where)
	}
	for i, r := range m.Rules {
		// Any Google account may reach the gate, so a rule may rest only on
		// what Google says about who controls the account.
		if preset == OIDCPresetGoogle && strings.TrimSpace(r.Claim) != workspaceDomainClaim {
			return fmt.Errorf("%s.rules[%d].claim: preset google takes only %s, the account's Workspace domain", where, i, workspaceDomainClaim)
		}
		if m.Invitations && strings.TrimSpace(r.Provision) == ProvisionNever {
			return fmt.Errorf("%s.rules[%d].provision: never admits only accounts that are linked already, "+
				"so with invitations: true use known or auto", where, i)
		}
	}
	return nil
}

// claimedDomains are the Workspace domains a google gate asks for at every
// sign-in: what it admits, and what its identity map lands people by.
func claimedDomains(g AuthGate) []string {
	out := slices.Clone(g.OIDC.AllowedDomains)
	if g.Identity != nil && g.Identity.TenantClaim == workspaceDomainClaim {
		for d := range g.Identity.AllowedTenants {
			out = append(out, strings.ToLower(d))
		}
	}
	if g.Identity != nil {
		for _, r := range g.Identity.Rules { // on this preset every rule is an hd rule
			out = append(out, r.Equals)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// checkAdoptLinks checks each identity_map.adopt_links against the gates it
// names, once every gate is resolved. Google gates only: Google gives an
// account the same id at every client, and another provider may not, so there
// the same id could be somebody else.
func checkAdoptLinks(gates []AuthGate) error {
	for _, g := range gates {
		if g.Identity == nil {
			continue
		}
		where := "auth.gates." + g.Name + ".identity_map.adopt_links"
		google := func(g AuthGate) bool { return g.OIDC != nil && g.OIDC.Preset == OIDCPresetGoogle }
		for _, n := range g.Identity.AdoptLinks {
			i := slices.IndexFunc(gates, func(o AuthGate) bool { return o.Name == n })
			switch {
			case n == g.Name:
				return fmt.Errorf("%s: names this gate itself", where)
			case i < 0:
				return fmt.Errorf("%s: no gate named %q; the older gate stays in auth.gates while its links are adopted "+
					"(hidden: true takes its button off the sign-in page)", where, n)
			case !google(g) || !google(gates[i]):
				return fmt.Errorf("%s: this gate and %q must both be preset: google, whose account id is the same at every client", where, n)
			}
			for _, d := range claimedDomains(gates[i]) {
				if !slices.ContainsFunc(g.Identity.Rules, func(r AuthTenantRule) bool { return r.Claim == workspaceDomainClaim && r.Equals == d }) {
					return fmt.Errorf("%s: gate %q admits people by the domain %q, so this gate needs a rule for it "+
						"(claim: hd, equals: %s); without one they would keep their access after leaving it", where, n, d, d)
				}
			}
			if c := gates[i].Identity; c != nil && c.TenantClaim != "" && c.TenantClaim != workspaceDomainClaim {
				return fmt.Errorf("%s: gate %q chooses the tenant by %s, which no rule of this gate can ask", where, n, c.TenantClaim)
			}
		}
	}
	return nil
}
