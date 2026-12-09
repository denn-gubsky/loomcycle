package config

import (
	"reflect"
	"strings"
	"testing"
)

// RFC HT P1: except_groups on an acl_bindings entry.

const exemptionYAML = `
acls:
  restricted:
    rules:
      - { effect: deny, actions: [read], resources: ["document:tenant:/kb/restricted/**"] }
groups:
  restricted-readers:
    tenant: acme
acl_bindings:
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [restricted-readers] }
  - { acl: restricted, group: staff, tenant: acme }
`

func TestResolveACLConfig_CarriesExceptGroups(t *testing.T) {
	c, err := loadACL(t, exemptionYAML)
	if err != nil {
		t.Fatal(err)
	}
	b := c.ResolvedACL.Bindings
	if len(b) != 2 || !reflect.DeepEqual(b[0].Binding.ExceptGroups, []string{"restricted-readers"}) || b[1].Binding.ExceptGroups != nil {
		t.Fatalf("bindings: %+v", b)
	}
}

func TestResolveACLConfig_RefusesAnExemptionItCannotHonour(t *testing.T) {
	for name, c := range map[string]struct{ yaml, want string }{
		"on a list with an allow": {`
acls:
  mixed:
    rules:
      - { effect: deny, actions: [read], resources: ["document:tenant:/kb/restricted/**"] }
      - { effect: allow, actions: [invoke], resources: ["tool:Read"] }
acl_bindings:
  - { acl: mixed, tenant_wide: true, tenant: acme, except_groups: [restricted-readers] }
`, "exemption_on_allow_list"},
		"on a user binding": {`
acl_bindings:
  - { acl: x, user: alice, tenant: acme, except_groups: [restricted-readers] }
`, "only on a tenant or group binding"},
		"an invalid group name": {`
acl_bindings:
  - { acl: x, tenant_wide: true, tenant: acme, except_groups: ["not a name"] }
`, "not a valid group name"},
		"seventeen names": {`
acl_bindings:
  - { acl: x, tenant_wide: true, tenant: acme, except_groups: [g1,g2,g3,g4,g5,g6,g7,g8,g9,g10,g11,g12,g13,g14,g15,g16,g17] }
`, "at most 16"},
	} {
		if _, err := loadACL(t, c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error naming %q", name, err, c.want)
		}
	}
}

// An exemption of a group every new user joins exempts every user a gate
// provisions: a load warns of it (the deployment's default floor here).
func TestResolveACLConfig_WarnsOfAnExemptFloorGroup(t *testing.T) {
	c, err := loadACL(t, `
acls:
  restricted:
    rules:
      - { effect: deny, actions: [read], resources: ["document:tenant:/kb/restricted/**"] }
groups:
  everyone:
    tenant: acme
  restricted-readers:
    tenant: acme
acl_bindings:
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [everyone] }
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [restricted-readers] }
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], `acl_bindings[0]: except_groups names "everyone"`) {
		t.Errorf("warnings: %q, want one for acl_bindings[0]", c.Warnings)
	}
}

// An exemption naming a group no yaml group of the tenant declares exempts
// nobody unless the store holds the group, which a load cannot see: it warns
// (a binding create refuses such a name outright).
func TestResolveACLConfig_WarnsOfAnExemptionNamingAnUndeclaredGroup(t *testing.T) {
	c, err := loadACL(t, `
acls:
  restricted:
    rules:
      - { effect: deny, actions: [read], resources: ["document:tenant:/kb/restricted/**"] }
groups:
  restricted-readers:
    tenant: acme
  elsewhere:
    tenant: other
acl_bindings:
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [restricted-readers] }
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [elsewhere] }
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], `acl_bindings[1]: except_groups names "elsewhere", which no yaml group of tenant "acme" declares`) {
		t.Errorf("warnings: %q, want one for acl_bindings[1]", c.Warnings)
	}
}
