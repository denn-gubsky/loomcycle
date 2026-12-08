package config

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// RFC HT P2: a password gate's manager_groups (D4) and the load-time inert
// check on the yaml groups and bindings (D5).

func TestResolveAuth_ManagerGroupsAreTrimmedAndDeduplicated(t *testing.T) {
	c := passwordGateConfig("", AuthGateConfig{ManagerGroups: []string{" kb-editors", "kb-editors", "reviewers"}})
	if err := resolveAuth(c); err != nil {
		t.Fatal(err)
	}
	if got := c.ResolvedAuth.Gates[0].Password.ManagerGroups; !reflect.DeepEqual(got, []string{"kb-editors", "reviewers"}) {
		t.Fatalf("manager_groups = %q", got)
	}
}

func TestResolveAuth_ManagerGroupsRefusesBadEntries(t *testing.T) {
	many := make([]string, 17)
	for i := range many {
		many[i] = "g" + string(rune('a'+i))
	}
	for name, c := range map[string]struct {
		groups []string
		want   string
	}{
		"an invalid name": {[]string{"not a name"}, "not a valid group name"},
		"seventeen names": {many, "at most 16"},
	} {
		cfg := passwordGateConfig("", AuthGateConfig{ManagerGroups: c.groups})
		if err := resolveAuth(cfg); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error naming %q", name, err, c.want)
		}
	}
}

func TestResolveAuth_ManagerGroupsOnlyOnAPasswordGate(t *testing.T) {
	c := &Config{Auth: AuthConfig{Gates: map[string]AuthGateConfig{"paste": {Kind: AuthGateKindToken, ManagerGroups: []string{"kb-editors"}}}}}
	if err := resolveAuth(c); err == nil || !strings.Contains(err.Error(), "manager_groups") {
		t.Fatalf("manager_groups on a token gate: %v", err)
	}
}

// managerGroupConfig is a password gate staff with manager group kb-editors,
// plus the access-control yaml src, resolved the way Load resolves it (auth
// first, then the access-control blocks).
func managerGroupConfig(t *testing.T, src string) error {
	t.Helper()
	c := passwordGateConfig("", AuthGateConfig{ManagerGroups: []string{"kb-editors"}})
	if err := yaml.Unmarshal([]byte(src), c); err != nil {
		t.Fatalf("yaml: %v", err)
	}
	if err := resolveAuth(c); err != nil {
		t.Fatal(err)
	}
	return ResolveACLConfig(c)
}

func TestResolveACLConfig_RefusesAManagerGroupThatIsNotInert(t *testing.T) {
	for name, c := range map[string]struct{ yaml, want string }{
		"bound by a binding": {`
acl_bindings:
  - { acl: ops, group: kb-editors, tenant: acme }
`, "is bound by acl_bindings[0]"},
		"with an external_id": {`
groups:
  kb-editors: { tenant: acme, external_id: "oidc:editors" }
`, "has an external_id"},
		"with a member group": {`
groups:
  kb-editors: { tenant: acme, groups: [contractors] }
  contractors: { tenant: acme }
`, "has member groups"},
		"inside another group": {`
groups:
  staff: { tenant: acme, groups: [kb-editors] }
  kb-editors: { tenant: acme }
`, `is a member of group "staff"`},
	} {
		err := managerGroupConfig(t, c.yaml)
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "manager_group_not_inert") {
			t.Errorf("%s: %v, want manager_group_not_inert naming %q", name, err, c.want)
		}
	}
}

// What a manager group is for: named in an exemption, with members of its
// own, and nothing else.
func TestResolveACLConfig_AcceptsAnInertManagerGroupNamedInAnExemption(t *testing.T) {
	err := managerGroupConfig(t, `
acls:
  restricted:
    rules:
      - { effect: deny, actions: [read], resources: ["document:tenant:/kb/restricted/**"] }
groups:
  kb-editors: { tenant: acme, members: [alice] }
acl_bindings:
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [kb-editors] }
`)
	if err != nil {
		t.Fatal(err)
	}
}
