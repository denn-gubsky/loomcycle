package config

import (
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// loadACL resolves the access-control blocks of src. A password gate named
// staff with the manager group kb-editors is configured beside them.
func loadACL(t *testing.T, src string) (*Config, error) {
	t.Helper()
	c := mustGateConfig(t, [3]string{"staff", "password", "manager_groups: [kb-editors]"})
	if err := yaml.Unmarshal([]byte(src), c); err != nil {
		t.Fatalf("yaml: %v", err)
	}
	mustResolve(t, c)
	return c, ResolveACLConfig(c)
}

func TestResolveACLConfig_BuildsTheStaticSet(t *testing.T) {
	c, err := loadACL(t, `
acls:
  support-tier-1:
    description: Support staff
    rules:
      - { effect: allow, actions: [run, read], resources: ["agent:chat/*"] }
      - { effect: deny, actions: [invoke], resources: ["tool:Bash"],
          when: { transport: [http], time: { days: [mon, tue], between: ["07:00", "20:00"], tz: UTC } } }
groups:
  support: { tenant: acme, description: tier 1, members: [alice, bob], groups: [support-contractors] }
  support-contractors: { tenant: acme, members: [carol] }
acl_bindings:
  - { acl: support-tier-1, group: support, tenant: acme }
  - { acl: read-only, tenant_wide: true, tenant: acme }
  - { acl: support-tier-1, user: dave }
`)
	if err != nil {
		t.Fatal(err)
	}
	st := c.ResolvedACL
	if st == nil || len(st.ACLs) != 1 || len(st.Groups) != 2 || len(st.Bindings) != 3 {
		t.Fatalf("resolved: %+v", st)
	}
	a := st.ACLs["support-tier-1"]
	if a.Name != "support-tier-1" || a.Description != "Support staff" || len(a.Rules) != 2 || a.Rules[1].When == nil || a.Rules[1].When.Time.TZ != "UTC" {
		t.Errorf("acl: %+v", a)
	}
	direct, graph := st.GroupsOf("acme", "carol")
	if len(direct) != 1 || direct[0] != "support-contractors" || len(graph["support"]) != 1 {
		t.Errorf("carol: direct=%v graph=%v", direct, graph)
	}
	if got := authz.Closure(graph, direct); len(got) != 2 || got[0] != "support" {
		t.Errorf("carol closure = %v", got)
	}
	if d, _ := st.GroupsOf("other", "alice"); len(d) != 0 {
		t.Errorf("another tenant sees alice in %v", d)
	}
	if b := st.BindingsIn("acme"); len(b) != 2 || b[1].SubjectKind != authz.SubjectTenant {
		t.Errorf("acme bindings = %+v", b)
	}
	if b := st.BindingsIn(""); len(b) != 1 || b[0].SubjectID != "dave" {
		t.Errorf("shared-tenant bindings = %+v", b)
	}
	// Nothing declared leaves nil.
	if c, err := loadACL(t, "agents: {}\n"); err != nil || c.ResolvedACL != nil {
		t.Errorf("empty: %+v %v", c.ResolvedACL, err)
	}
}

// What the access-control engine would refuse fails the load.
func TestResolveACLConfig_Refuses(t *testing.T) {
	rule := func(r string) string { return "acls: { x: { rules: [{ " + r + " }] } }\n" }
	binding := func(b string) string { return "acl_bindings: [{ acl: x, " + b + " }]\n" }
	const notInert = "manager_group_not_inert"
	for _, tc := range []struct {
		name, src string
		wants     []string
	}{
		{"bad verb", rule(`effect: allow, actions: [read], resources: ["tool:*"]`), []string{"is not a verb of tool"}},
		{"unknown field", rule(`effect: allow, actions: [run], resources: ["agent:*"], extra: 1`), []string{"unknown field \"extra\""}},
		{"unknown type", rule(`effect: allow, actions: [run], resources: ["nosuch:*"]`), []string{"is not a catalog type"}},
		{"builtin name", `acls: { "builtin:admin": { rules: [{ effect: allow, actions: [run], resources: ["agent:*"] }] } }`, []string{"is a built-in name"}},
		{"empty rules", "acls: { x: { rules: [] } }", []string{"no rules"}},
		{"group cycle", "groups: { a: { groups: [b] }, b: { groups: [a] } }", []string{"nested inside itself"}},
		{"group self", "groups: { a: { groups: [a] } }", []string{"lists itself"}},
		{"group undeclared", "groups: { a: { groups: [nosuch] } }", []string{"\"nosuch\" is not declared"}},
		{"group cross-tenant", "groups: { a: { tenant: t1, groups: [b] }, b: { tenant: t2 } }", []string{"not declared in tenant \"t1\""}},
		{"binding two subjects", binding("user: a, group: g"), []string{"exactly one of user"}},
		{"binding no subject", binding("tenant: acme"), []string{"exactly one of user"}},
		{"binding bad acl name", `acl_bindings: [{ acl: "bad name!", user: a }]`, []string{"bad name!"}},

		// RFC HT P1: an exemption it cannot honour.
		{"exemption of a list with an allow", `
acls:
  mixed:
    rules:
      - { effect: deny, actions: [read], resources: ["document:tenant:/kb/restricted/**"] }
      - { effect: allow, actions: [invoke], resources: ["tool:Read"] }
acl_bindings: [{ acl: mixed, tenant_wide: true, tenant: acme, except_groups: [restricted-readers] }]
`, []string{"exemption_on_allow_list"}},
		{"exemption on a user binding", binding("user: alice, except_groups: [readers]"), []string{"only on a tenant or group binding"}},
		{"exemption of an invalid group name", binding(`tenant_wide: true, except_groups: ["not a name"]`), []string{"not a valid group name"}},
		{"seventeen exemptions", binding("tenant_wide: true, except_groups: [g1,g2,g3,g4,g5,g6,g7,g8,g9,g10,g11,g12,g13,g14,g15,g16,g17]"), []string{"at most 16"}},

		// RFC HT P2, D5: a password gate's manager group may be named in an
		// exemption and hold members of its own, and nothing else.
		{"manager group bound", "acl_bindings: [{ acl: ops, group: kb-editors, tenant: acme }]", []string{notInert, "is bound by acl_bindings[0]"}},
		{"manager group with an external_id", "groups: { kb-editors: { tenant: acme, external_id: 'oidc:editors' } }", []string{notInert, "has an external_id"}},
		{"manager group with a member group", "groups: { kb-editors: { tenant: acme, groups: [contractors] }, contractors: { tenant: acme } }", []string{notInert, "has member groups"}},
		{"manager group inside another", "groups: { staff: { tenant: acme, groups: [kb-editors] }, kb-editors: { tenant: acme } }", []string{notInert, `is a member of group "staff"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadACL(t, tc.src)
			wantError(t, err, tc.wants...)
		})
	}
}

func TestResolveACLConfig_ExceptGroups(t *testing.T) {
	c, err := loadACL(t, `
acls:
  restricted:
    rules: [{ effect: deny, actions: [read], resources: ["document:tenant:/kb/restricted/**"] }]
groups:
  kb-editors: { tenant: acme, members: [alice] }
  readers: { tenant: acme }
  everyone: { tenant: acme }
  elsewhere: { tenant: other }
acl_bindings:
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [readers, kb-editors] }
  - { acl: restricted, group: staff, tenant: acme }
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [everyone] }
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [elsewhere] }
`)
	if err != nil {
		t.Fatal(err)
	}
	if b := c.ResolvedACL.Bindings; !reflect.DeepEqual(b[0].Binding.ExceptGroups, []string{"readers", "kb-editors"}) || b[1].Binding.ExceptGroups != nil {
		t.Errorf("bindings: %+v", b)
	}
	// An exemption of a group every new user joins exempts every user a gate
	// provisions (the deployment's default floor here). One of a group no yaml
	// group of the tenant declares exempts nobody, unless the store holds the
	// group, which a load cannot see (a binding create refuses such a name).
	if len(c.Warnings) != 2 || !warned(c, `acl_bindings[2]: except_groups names "everyone"`) ||
		!warned(c, `acl_bindings[3]: except_groups names "elsewhere", which no yaml group of tenant "acme" declares`) {
		t.Errorf("warnings: %q, want one each for acl_bindings 2 and 3", c.Warnings)
	}
}

// RFC EZ P5: acl_modes raises a tenant's mode above LOOMCYCLE_ACL, never
// lowers it, ordered by what each mode refuses (shadow < compat < enforce).
func TestResolveACLModes_AnEntryMayOnlyBeStricter(t *testing.T) {
	for _, tc := range []struct {
		deployment string
		modes      map[string]string
		want       map[string]authz.Mode
		wantErr    string
	}{
		{"", nil, nil, ""},
		{"", map[string]string{"acme": "enforce"}, map[string]authz.Mode{"acme": authz.ModeEnforce}, ""},
		{"compat", map[string]string{"acme": "Compat"}, map[string]authz.Mode{"acme": authz.ModeCompat}, ""},
		{"shadow", map[string]string{"acme": "compat", "beta": "enforce"},
			map[string]authz.Mode{"acme": authz.ModeCompat, "beta": authz.ModeEnforce}, ""},
		// Shadow honours no deny, so it is below compat, not between compat
		// and enforce: a tenant cannot drop its denies through the map.
		{"compat", map[string]string{"acme": "shadow"}, nil, "refuses less than the deployment's LOOMCYCLE_ACL=compat"},
		{"enforce", map[string]string{"acme": "compat"}, nil, "refuses less than the deployment's LOOMCYCLE_ACL=enforce"},
		{"", map[string]string{"acme": "strict"}, nil, `acl_modes.acme: "strict" is not one of`},
		{"", map[string]string{"acme": ""}, nil, "acl_modes.acme: a mode is required"},
		{"", map[string]string{"": "enforce"}, nil, `acl_modes: "" is not a tenant id`},
		{"", map[string]string{" acme": "enforce"}, nil, `acl_modes: " acme" is not a tenant id`},
		{"bogus", map[string]string{"acme": "enforce"}, nil, "LOOMCYCLE_ACL"},
	} {
		c := &Config{Env: Env{ACLMode: tc.deployment}, ACLModes: tc.modes}
		wantRefusal(t, ResolveACLModes(c), tc.wantErr)
		if !reflect.DeepEqual(c.ResolvedACLModes, tc.want) { // a refused map is not kept
			t.Errorf("LOOMCYCLE_ACL=%q %v: resolved %v, want %v", tc.deployment, tc.modes, c.ResolvedACLModes, tc.want)
		}
	}
}

// A tenant raised above compat makes the audit stream mandatory, as
// LOOMCYCLE_ACL above compat does, and the reason names the entry.
func TestResolveACLModes_ATenantAboveCompatRequiresTheAuditStream(t *testing.T) {
	c := &Config{ACLModes: map[string]string{"beta": "compat", "acme": "enforce"}}
	if got := c.AuditRequiredReason(0); got != "acl_modes.acme is enforce" {
		t.Errorf("reason = %q, want acl_modes.acme is enforce", got)
	}
	if !c.auditStoreOn(false) {
		t.Error("auditStoreOn: a tenant on enforce must turn the store-backed stream on")
	}
	c = &Config{ACLModes: map[string]string{"beta": "compat"}}
	if got := c.AuditRequiredReason(0); got != "" {
		t.Errorf("a compat entry under a compat deployment: reason = %q, want none", got)
	}
}

// The yaml key reaches the resolved map through Load, and a lowering entry
// fails the load (so `loomcycle validate` and a reload refuse it too).
func TestLoad_ACLModesAreValidatedAtLoad(t *testing.T) {
	// Shadow requires the audit stream, which signs with a derived key.
	t.Setenv("LOOMCYCLE_SECRET_KEY", "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
	t.Setenv("LOOMCYCLE_ACL", "shadow")
	if c := mustLoadYAML(t, "acl_modes: { acme: compat }\n"); c.ResolvedACLModes["acme"] != authz.ModeCompat {
		t.Errorf("resolved = %v, want acme compat", c.ResolvedACLModes)
	}
	t.Setenv("LOOMCYCLE_ACL", "enforce")
	refuseYAML(t, "acl_modes: { acme: compat }\n", "acl_modes.acme")
}

// A LOOMCYCLE_ACL_LIVE value it did not know used to count as set and off, so
// `yes` turned live access checking off under enforce: the opposite of what
// was written. Only 1/true and 0/false are settings; anything else stops the
// load, and the error names the variable and the values it takes.
func TestLoad_ACLLiveReadsOnlyItsSpelledSettings(t *testing.T) {
	for value, want := range map[string]string{
		"": "unset", "   ": "unset",
		"1": "on", "true": "on", "TRUE": "on", " True ": "on",
		"0": "off", "false": "off", "FALSE": "off",
		"yes": "refused", "on": "refused", "2": "refused",
	} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_ACL_LIVE", value)
			if want == "refused" {
				refuseYAML(t, yamlDefaults, "LOOMCYCLE_ACL_LIVE", "1", "true", "0", "false")
				return
			}
			env := mustLoadYAML(t, yamlDefaults).Env
			if env.ACLLive != (want == "on") || env.ACLLiveSet != (want != "unset") {
				t.Errorf("live=%v set=%v, want %s", env.ACLLive, env.ACLLiveSet, want)
			}
		})
	}
}
