package fluid

import (
	"encoding/json"
	"math"
	"strings"
)

// Per-node design choices (RFC HM Amendment 4, §A4.8, D23). A few node
// props pick among the design's own options, never a raw value: the shell
// maps each to a selector of its stylesheet, as it does a design's
// component choices.
//
//   - variant on button and choice: primary, secondary, ghost or danger;
//   - size on controls, text and heading: sm, md or lg;
//   - gap and pad on containers: steps of the design's space unit, 0-12;
//   - style on a card: one of the design's card styles.
//
// A prop is checked only on the types it applies to. On any other type it
// stays what an unknown prop has always been, free and ignored by the page,
// so a tree that already carried one is still read.

// MaxNodeSteps bounds gap and pad, as the design's own space steps are.
const MaxNodeSteps = 12

var (
	nodeVariants = []string{"primary", "secondary", "ghost", "danger"}
	nodeSizes    = []string{"sm", "md", "lg"}
	nodeSized    = typeSet("button", "choice", "choices", "text_input", "number_input", "date_input", "slider", "toggle", TypeRating, ThemeSwitchType, "text", "heading")
	nodeSpaced   = typeSet("screen", "stack", "row", "grid", "card", "form")
)

func typeSet(types ...string) map[string]bool {
	m := make(map[string]bool, len(types))
	for _, t := range types {
		m[t] = true
	}
	return m
}

// designProps are the props, the types each applies to, and the check of
// its value.
var designProps = []struct {
	prop  string
	types map[string]bool
	check func(n *Node, prop string, raw json.RawMessage) error
}{
	{"variant", typeSet("button", "choice"), designEnum(nodeVariants)},
	{"size", nodeSized, designEnum(nodeSizes)},
	{"gap", nodeSpaced, designSteps},
	{"pad", nodeSpaced, designSteps},
	{"style", typeSet("card"), designEnum(componentSpecs["card"]["style"].enum)},
}

func checkDesignProps(n *Node) error {
	for _, d := range designProps {
		raw, ok := n.Props[d.prop]
		if !ok || !d.types[n.Type] {
			continue
		}
		if err := d.check(n, d.prop, raw); err != nil {
			return err
		}
	}
	return nil
}

func designEnum(allowed []string) func(n *Node, prop string, raw json.RawMessage) error {
	return func(n *Node, prop string, raw json.RawMessage) error {
		var s string
		if json.Unmarshal(raw, &s) != nil || !contains(allowed, s) {
			return invalidf("node %q: a %s's %s must be one of %s", n.ID, n.Type, prop, strings.Join(allowed, ", "))
		}
		return nil
	}
}

func designSteps(n *Node, prop string, raw json.RawMessage) error {
	var f float64
	if json.Unmarshal(raw, &f) != nil || f < 0 || f > MaxNodeSteps || f != math.Trunc(f) {
		return invalidf("node %q: a %s's %s must be a whole number of steps, 0 to %d", n.ID, n.Type, prop, MaxNodeSteps)
	}
	return nil
}
