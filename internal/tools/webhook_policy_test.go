package tools

import (
	"slices"
	"testing"
)

// A sub-agent calls only the webhooks both its own definition lists and its
// parent's run holds (RFC HX D7).
func TestRunPolicyInherit_WebhooksAreTheIntersectionOfChildAndParent(t *testing.T) {
	for _, c := range []struct {
		name              string
		parent, own, want []string
	}{
		{"the child lists more than the parent holds", []string{"a", "b"}, []string{"a", "b", "c"}, []string{"a", "b"}},
		{"the child lists none", []string{"a", "b"}, nil, nil},
		{"the parent holds none", nil, []string{"a", "b", "c"}, nil},
		{"the child lists less than the parent holds", []string{"a", "b", "c"}, []string{"c"}, []string{"c"}},
		{"no name in common", []string{"a"}, []string{"b"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			parent := RunPolicy{Webhooks: WebhookGrant{Names: c.parent}}
			child := parent.Inherit(ChildGrant{Own: RunPolicy{Webhooks: WebhookGrant{Names: c.own}}})
			if !slices.Equal(child.Webhooks.Names, c.want) {
				t.Errorf("parent %v, own %v: child holds %v, want %v", c.parent, c.own, child.Webhooks.Names, c.want)
			}
		})
	}
}

// Zero grants nothing, and a grant is exact names: no pattern, no prefix.
func TestWebhookGrant_AllowsOnlyAnExactGrantedName(t *testing.T) {
	if (WebhookGrant{}).Allows("a") {
		t.Error("the zero grant allowed a webhook")
	}
	g := WebhookGrant{Names: []string{"deploy-hook"}}
	if !g.Allows("deploy-hook") {
		t.Error("a granted name was refused")
	}
	for _, n := range []string{"deploy", "deploy-hook-2", "*", ""} {
		if g.Allows(n) {
			t.Errorf("%q was allowed by a grant of [deploy-hook]", n)
		}
	}
	if (WebhookGrant{Names: []string{"*"}}).Allows("deploy-hook") {
		t.Error("a \"*\" entry acted as a wildcard")
	}
}
