package authz

import (
	"strings"
	"testing"
	"time"
)

func walkSet(t *testing.T, rules ...Rule) *Effective {
	t.Helper()
	eff, err := Compile(Input{Subject: Subject{TenantID: "t", ID: "bob"}, Now: time.Now(),
		ACLs:     map[string]ACLVersion{"l": {ACL: ACL{Name: "l", Rules: rules}, Version: 1}},
		Bindings: []Binding{{ACL: "l", SubjectKind: SubjectTenant}}})
	if err != nil {
		t.Fatal(err)
	}
	return eff
}

func walkRule(effect Effect, resources ...string) Rule {
	return Rule{Effect: effect, Actions: []string{"read"}, Resources: resources}
}

// A label value is never read as a pattern: one holding a / or a glob is
// matched only by the rule that encodes it, or by one covering every value.
func TestWalkName_AValueMatchesOnlyTheRuleThatEncodesIt(t *testing.T) {
	for value, selector := range map[string]string{
		"p_81": "project/p_81", "a/b": "project/a%2Fb", "*": "project/%2A", "p?": "project/p%3F", "50%": "project/50%25",
		"two words": "project/two%20words", "ü": "project/%C3%BC", "a,b(c)": "project/a,b(c)", "..": "",
	} {
		name := WalkName("project", value)
		if selector != "" {
			if name != selector {
				t.Errorf("WalkName(%q) = %s, want %s", value, name, selector)
			}
			if got := walkSet(t, walkRule(Allow, "walk:"+selector)).Quick("walk", "read", name); got != Allowed {
				t.Errorf("walk:%s on value %q = %v, want allowed", selector, value, got)
			}
			if l, ok := WalkPattern(selector); !ok || l != (WalkLabel{"project", value}) {
				t.Errorf("WalkPattern(%s) = %+v, %v; want the value back", selector, l, ok)
			}
		}
		if got := walkSet(t, walkRule(Allow, "walk:project/*")).Quick("walk", "read", name); got != Allowed {
			t.Errorf("walk:project/* on value %q = %v, want allowed", value, got)
		}
		if value != "p_81" {
			if got := walkSet(t, walkRule(Allow, "walk:project/p_81")).Quick("walk", "read", name); got != NoMatch {
				t.Errorf("walk:project/p_81 on value %q = %v, want no match", value, got)
			}
		}
	}
}

func TestRule_AWalkSelectorThatCouldMatchNothingIsRefused(t *testing.T) {
	for _, ok := range []string{"*", "**", "project/*", "project/p_*", "*/p_81", "project/a%2Fb"} {
		if err := walkRule(Deny, "walk:"+ok).Validate(); err != nil {
			t.Errorf("walk:%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "project", "project/", "/p", "project/a/b", "project/a%2fb", "project/%41", "project/5%", "project/ü", "project/two words"} {
		if err := walkRule(Deny, "walk:"+bad).Validate(); err == nil {
			t.Errorf("walk:%s was accepted", bad)
		}
	}
}

// What a listing is narrowed by covers everything the selector could match.
func TestWalkPattern_IsNeverNarrowerThanTheSelector(t *testing.T) {
	for name, want := range map[string]struct {
		l  WalkLabel
		ok bool
	}{
		"*": {WalkLabel{}, false}, "pro*/x": {WalkLabel{}, false}, "**/x": {WalkLabel{}, false},
		"project/*": {WalkLabel{Label: "project"}, true}, "project/p_*": {WalkLabel{Label: "project"}, true},
	} {
		if l, ok := WalkPattern(name); l != want.l || ok != want.ok {
			t.Errorf("WalkPattern(%s) = %+v, %v; want %+v, %v", name, l, ok, want.l, want.ok)
		}
	}
}

func TestBaselines_NoMemberHoldsWalkRead(t *testing.T) {
	for _, name := range []string{BaselineMember, BaselineIsolated, BaselineAuthManager, BaselineSCIMProvisioner} {
		for _, r := range Baselines()[name].Rules {
			for _, res := range r.Resources {
				if strings.HasPrefix(res, "walk:") {
					t.Errorf("baseline %s names %s: reading a colleague's walk is held by grant only", name, res)
				}
			}
		}
	}
}
