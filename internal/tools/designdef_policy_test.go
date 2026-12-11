package tools

import (
	"slices"
	"testing"
)

func TestNarrowDesignDefScopes_ChildHoldsOnlyWhatItsParentHolds(t *testing.T) {
	for _, c := range []struct {
		parent, own, want []string
	}{
		{nil, []string{"any"}, nil},
		{nil, []string{"named:acme"}, nil},
		{[]string{"any"}, []string{"named:acme"}, []string{"named:acme"}},
		{[]string{"any"}, nil, nil},
		{[]string{"named:acme"}, []string{"any"}, []string{"named:acme"}},
		{[]string{"named:acme"}, []string{"named:acme", "named:beta"}, []string{"named:acme"}},
		{[]string{"named:beta"}, []string{"named:acme"}, nil},
	} {
		got := NarrowDesignDefScopes(c.parent, c.own)
		if !slices.Equal(got, c.want) {
			t.Errorf("parent %v own %v: %v, want %v", c.parent, c.own, got, c.want)
		}
	}
}

func TestDesignDefPolicy_AllowsOnlyGrantedNames(t *testing.T) {
	if (DesignDefPolicyValue{}).Allows("acme") {
		t.Error("an empty grant allowed a write")
	}
	p := DesignDefPolicyValue{Scopes: []string{"named:acme"}}
	if !p.Allows("acme") || p.Allows("beta") {
		t.Error("named:acme")
	}
	if !(DesignDefPolicyValue{Scopes: []string{"any"}}).Allows("beta") {
		t.Error("any")
	}
}
