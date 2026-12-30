package config

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// RFC EY §9 — config-declared access control. The yaml carries the same
// shapes the HTTP surfaces take; the rules are validated by the engine's own
// strict parser at load, so an unenforceable entry fails the boot (and
// `loomcycle validate`) rather than silently granting nothing.
//
//	acls:
//	  support-tier-1:
//	    description: Support staff
//	    rules:
//	      - { effect: allow, actions: [run, read], resources: ["agent:chat/*"] }
//	      - { effect: deny,  actions: [invoke],    resources: ["tool:Bash"] }
//	groups:
//	  support:
//	    tenant: acme
//	    members: [alice, bob]
//	    groups: [support-contractors]
//	acl_bindings:
//	  - { acl: support-tier-1, group: support, tenant: acme }
//	  - { acl: read-only, tenant_wide: true, tenant: acme }
//	  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [restricted-readers] }

// ACLDefConfig is one declared rule list.
type ACLDefConfig struct {
	Description string           `yaml:"description"`
	Rules       []map[string]any `yaml:"rules"`
}

// GroupConfig is one declared group.
type GroupConfig struct {
	Tenant      string   `yaml:"tenant"`
	Description string   `yaml:"description"`
	ExternalID  string   `yaml:"external_id"`
	Members     []string `yaml:"members"`
	Groups      []string `yaml:"groups"`
}

// ACLBindingConfig is one declared binding. Exactly one of user, group,
// token or tenant_wide names the subject.
type ACLBindingConfig struct {
	Tenant     string    `yaml:"tenant"`
	ACL        string    `yaml:"acl"`
	User       string    `yaml:"user"`
	Group      string    `yaml:"group"`
	Token      string    `yaml:"token"`
	TenantWide bool      `yaml:"tenant_wide"`
	ExpiresAt  time.Time `yaml:"expires_at"`

	// ExceptGroups names the groups the binding does not apply to (RFC HT
	// D1): only on a tenant_wide or group binding of a list that only denies.
	ExceptGroups []string `yaml:"except_groups"`
}

// ResolveACLModes validates acl_modes (RFC EZ P5) against the deployment's
// LOOMCYCLE_ACL and builds Config.ResolvedACLModes. An entry may only raise
// a tenant's mode (authz.Mode.Strictness): one below the deployment's would
// drop denies the operator set fleet-wide, so it fails the load instead.
//
//	acl_modes:
//	  acme: enforce
func ResolveACLModes(c *Config) error {
	c.ResolvedACLModes = nil
	if len(c.ACLModes) == 0 {
		return nil
	}
	deployment, err := authz.ParseMode(c.Env.ACLMode)
	if err != nil {
		return err
	}
	tenants := make([]string, 0, len(c.ACLModes))
	for t := range c.ACLModes {
		tenants = append(tenants, t)
	}
	sort.Strings(tenants)
	out := make(map[string]authz.Mode, len(tenants))
	for _, t := range tenants {
		if strings.TrimSpace(t) == "" || strings.TrimSpace(t) != t {
			return fmt.Errorf("acl_modes: %q is not a tenant id", t)
		}
		raw := c.ACLModes[t]
		if strings.TrimSpace(raw) == "" {
			return fmt.Errorf("acl_modes.%s: a mode is required (compat, shadow or enforce)", t)
		}
		m, err := authz.ParseMode(raw)
		if err != nil {
			return fmt.Errorf("acl_modes.%s: %q is not one of compat, shadow, enforce", t, raw)
		}
		if m.Strictness() < deployment.Strictness() {
			return fmt.Errorf("acl_modes.%s: %s refuses less than the deployment's LOOMCYCLE_ACL=%s "+
				"(shadow < compat < enforce); a tenant's mode may only be stricter", t, m, deployment)
		}
		out[t] = m
	}
	c.ResolvedACLModes = out
	return nil
}

// ResolveACLConfig validates the acls / groups / acl_bindings blocks and
// builds Config.ResolvedACL. Every refusal names the entry. Exported so a
// test that builds a Config without Load can resolve it.
func ResolveACLConfig(c *Config) error {
	if len(c.ACLs) == 0 && len(c.Groups) == 0 && len(c.ACLBindings) == 0 {
		c.ResolvedACL = nil
		return nil
	}
	out := &authz.Static{ACLs: map[string]authz.ACL{}}
	names := make([]string, 0, len(c.ACLs))
	for name := range c.ACLs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		def := c.ACLs[name]
		if authz.IsBuiltin(name) {
			return fmt.Errorf("acls: %q is a built-in name", name)
		}
		raw, err := json.Marshal(def.Rules)
		if err != nil {
			return fmt.Errorf("acls.%s: %w", name, err)
		}
		rules, err := authz.ParseRules(raw)
		if err != nil {
			return fmt.Errorf("acls.%s: %w", name, err)
		}
		a := authz.ACL{Name: name, Description: def.Description, Rules: rules}
		if err := a.Validate(); err != nil {
			return fmt.Errorf("acls: %w", err)
		}
		out.ACLs[name] = a
	}
	gnames := make([]string, 0, len(c.Groups))
	for name := range c.Groups {
		gnames = append(gnames, name)
	}
	sort.Strings(gnames)
	graphs := map[string]authz.GroupGraph{}
	for _, name := range gnames {
		g := c.Groups[name]
		if !authz.ValidName(name) {
			return fmt.Errorf("groups: %q is not a valid name", name)
		}
		for _, m := range g.Groups {
			if m == name {
				return fmt.Errorf("groups.%s: lists itself as a member", name)
			}
			if _, ok := c.Groups[m]; !ok || c.Groups[m].Tenant != g.Tenant {
				return fmt.Errorf("groups.%s: member group %q is not declared in tenant %q", name, m, g.Tenant)
			}
		}
		if graphs[g.Tenant] == nil {
			graphs[g.Tenant] = authz.GroupGraph{}
		}
		graphs[g.Tenant][name] = append(graphs[g.Tenant][name], g.Groups...)
		out.Groups = append(out.Groups, authz.StaticGroup{Tenant: g.Tenant, Name: name, Description: g.Description, ExternalID: g.ExternalID,
			Members: append([]string(nil), g.Members...), Groups: append([]string(nil), g.Groups...)})
	}
	for tenant, graph := range graphs {
		if err := authz.ValidateGroupGraph(graph); err != nil {
			return fmt.Errorf("groups (tenant %q): %w", tenant, err)
		}
	}
	for i, b := range c.ACLBindings {
		bind := authz.Binding{ACL: b.ACL, ExpiresAt: b.ExpiresAt, ExceptGroups: b.ExceptGroups}
		set := 0
		if b.User != "" {
			bind.SubjectKind, bind.SubjectID = authz.SubjectUser, b.User
			set++
		}
		if b.Group != "" {
			bind.SubjectKind, bind.SubjectID = authz.SubjectGroup, b.Group
			set++
		}
		if b.Token != "" {
			bind.SubjectKind, bind.SubjectID = authz.SubjectToken, b.Token
			set++
		}
		if b.TenantWide {
			bind.SubjectKind = authz.SubjectTenant
			set++
		}
		if set != 1 {
			return fmt.Errorf("acl_bindings[%d]: exactly one of user, group, token or tenant_wide must be set", i)
		}
		if err := bind.Validate(); err != nil {
			return fmt.Errorf("acl_bindings[%d]: %w", i, err)
		}
		// RFC HT D2: an exemption only on a list that only denies. A yaml
		// list resolves before any stored one, so this is the list the
		// binding reaches; one only the store has is checked when it is
		// written, and the engine voids an exemption on a list that holds
		// an allow either way.
		if a, ok := out.ACLs[bind.ACL]; ok && len(bind.ExceptGroups) > 0 && a.HasAllow() {
			return fmt.Errorf("acl_bindings[%d]: except_groups is allowed only on a list that only denies, and %q holds an allow rule (exemption_on_allow_list)", i, bind.ACL)
		}
		// A binding may name a list only the store has: the resolver reports
		// it missing until the list exists, and it matches nothing before.
		out.Bindings = append(out.Bindings, authz.StaticBinding{Tenant: b.Tenant, Binding: bind})
	}
	if err := checkManagerGroupsInert(c, out); err != nil {
		return err
	}
	c.ResolvedACL = out
	c.Warnings = append(c.Warnings, floorExemptionWarnings(c)...)
	c.Warnings = append(c.Warnings, undeclaredExemptionWarnings(c)...)
	return nil
}

// checkManagerGroupsInert refuses a yaml group or binding that would give a
// password gate's manager group an effect of its own (RFC HT D5): a binding
// on it, nesting either way, or an external_id. A manager group then
// matters only through an except_groups entry, which D2 keeps to lifting
// denies an operator made liftable. Groups are per tenant and a gate serves
// every tenant, so a name is checked in every tenant. The store's rows, which
// a load cannot see, are checked at each grant and each write.
func checkManagerGroupsInert(c *Config, out *authz.Static) error {
	gateOf := map[string]string{}
	for _, g := range c.ResolvedAuth.Gates {
		if g.Password == nil {
			continue
		}
		for _, name := range g.Password.ManagerGroups {
			if _, ok := gateOf[name]; !ok {
				gateOf[name] = g.Name
			}
		}
	}
	if len(gateOf) == 0 {
		return nil
	}
	refuse := func(name, why string) error {
		return fmt.Errorf("auth.gates.%s.manager_groups: group %q %s; a manager group may carry no binding, "+
			"no nesting and no external_id (manager_group_not_inert)", gateOf[name], name, why)
	}
	for _, g := range out.Groups {
		if _, ok := gateOf[g.Name]; ok {
			if g.ExternalID != "" {
				return refuse(g.Name, "has an external_id in groups")
			}
			if len(g.Groups) > 0 {
				return refuse(g.Name, "has member groups in groups")
			}
		}
		for _, m := range g.Groups {
			if _, ok := gateOf[m]; ok {
				return refuse(m, fmt.Sprintf("is a member of group %q", g.Name))
			}
		}
	}
	for i, b := range out.Bindings {
		if b.Binding.SubjectKind != authz.SubjectGroup {
			continue
		}
		if _, ok := gateOf[b.Binding.SubjectID]; ok {
			return refuse(b.Binding.SubjectID, fmt.Sprintf("is bound by acl_bindings[%d]", i))
		}
	}
	return nil
}

// FloorGroups maps each group every new user joins (the deployment's
// new_user groups and each gate's) to where it is set: an exemption naming
// one covers every user a gate provisions (RFC HT).
func (p AuthPolicy) FloorGroups() map[string][]string {
	floor := map[string][]string{}
	add := func(where string, groups []string) {
		for _, g := range groups {
			floor[g] = append(floor[g], where)
		}
	}
	add("auth.lifecycle.new_user", p.NewUserFloor().Groups)
	for _, g := range p.Gates {
		if g.Password != nil && g.Password.NewUserGroups != nil {
			add("auth.gates."+g.Name, g.Password.NewUserGroups)
		}
		if g.Identity != nil && g.Identity.NewUser.Groups != nil {
			add("auth.gates."+g.Name, g.Identity.NewUser.Groups)
		}
		if g.Identity != nil {
			for _, r := range g.Identity.Rules {
				add("auth.gates."+g.Name, r.NewUser.Groups)
			}
		}
	}
	return floor
}

// floorExemptionWarnings warns of a yaml binding that exempts a group every
// new user joins (the deployment's new_user groups or a gate's): the
// exemption then covers every user a gate provisions, which an operator
// rarely means — an exempt group should be one somebody is put in. It warns
// rather than fails: a deployment may mean it, and the store's bindings,
// which a load cannot see, are not checked.
func floorExemptionWarnings(c *Config) []string {
	floor := c.ResolvedAuth.FloorGroups()
	var out []string
	for i, b := range c.ACLBindings {
		for _, e := range b.ExceptGroups {
			if where, ok := floor[e]; ok {
				out = append(out, fmt.Sprintf("acl_bindings[%d]: except_groups names %q, a group new users join (%s): every user those provision is exempt from %q",
					i, e, strings.Join(where, ", "), b.ACL))
			}
		}
	}
	return out
}

// undeclaredExemptionWarnings warns of a yaml binding whose except_groups
// names a group no yaml group of its tenant declares. A stored group of that
// name would make it real, and a load cannot see the store, so it warns
// rather than fails; until such a group exists the name exempts nobody, and
// whoever creates the group decides who is exempt (a binding create through
// the API refuses the name outright).
func undeclaredExemptionWarnings(c *Config) []string {
	var out []string
	for i, b := range c.ACLBindings {
		for _, e := range b.ExceptGroups {
			if g, ok := c.Groups[e]; !ok || g.Tenant != b.Tenant {
				out = append(out, fmt.Sprintf("acl_bindings[%d]: except_groups names %q, which no yaml group of tenant %q declares: "+
					"unless the store holds that group it exempts nobody, and whoever creates it decides who is exempt from %q", i, e, b.Tenant, b.ACL))
			}
		}
	}
	return out
}
