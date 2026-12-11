package tools

import "slices"

// DesignDefPolicyValue is the per-run DesignSystemDef-tool policy (RFC HM
// Amendment 4 §A4.9). Scopes is the design_def_scopes grant: "any" or
// "named:<design-name>" entries. Empty denies every write; reads (get, list)
// and using a stored design on a surface need no grant.
type DesignDefPolicyValue struct {
	Scopes []string
}

// Allows reports whether the policy lets the run write the design name.
func (p DesignDefPolicyValue) Allows(name string) bool {
	return slices.Contains(p.Scopes, "any") || slices.Contains(p.Scopes, "named:"+name)
}

// NarrowDesignDefScopes is a spawned child's design_def_scopes: its own grant
// within its parent's, so a sub-agent writes a design only when its parent
// may (§A4.9). A parent with "any" leaves the child its own; a child with
// "any" gets the parent's; otherwise the names both hold.
func NarrowDesignDefScopes(parent, own []string) []string {
	switch {
	case slices.Contains(parent, "any"):
		return own
	case slices.Contains(own, "any"):
		return slices.Clone(parent)
	}
	var out []string
	for _, sc := range own {
		if slices.Contains(parent, sc) && !slices.Contains(out, sc) {
			out = append(out, sc)
		}
	}
	return out
}
