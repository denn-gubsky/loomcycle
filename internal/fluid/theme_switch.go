package fluid

import (
	"encoding/json"
	"fmt"
	"strings"
)

// The person's theme switch (RFC HM Amendment 4, §A4.5, D19). A
// theme_switch node draws the design's themes as a segmented control; the
// person's tap switches the page at once, and the core stores the theme by
// compare-and-set (set_by person) and publishes the event below on input,
// with no wake. Its event is the core's, not the agent's to declare: the
// node takes no "on", so it can neither wake the agent nor carry a
// prepared reaction.
const (
	ThemeSwitchType = "theme_switch"
	// ThemeEvent is the event a theme switch publishes, its value the
	// theme picked.
	ThemeEvent = "theme"
	// Bounds of a switch's themes.
	minSwitchThemes = 2
	maxSwitchThemes = MaxThemes
)

// themeSwitchHandler is the switch's one event: theme, on input. A node
// declares it by being a theme switch.
func themeSwitchHandler(n *Node, name string) (Handler, bool) {
	if n.Type == ThemeSwitchType && name == ThemeEvent {
		return Handler{Event: ThemeEvent}, true
	}
	return Handler{}, false
}

// SwitchThemes are the themes a theme switch lists, in its order; nil when
// the prop is unreadable (checkThemeSwitch refuses such a node).
func SwitchThemes(n *Node) []string {
	var themes []string
	if err := json.Unmarshal(n.Props["themes"], &themes); err != nil {
		return nil
	}
	return themes
}

func checkThemeSwitch(n *Node) error {
	themes := SwitchThemes(n)
	if len(themes) < minSwitchThemes || len(themes) > maxSwitchThemes {
		return invalidf("node %q: a theme_switch needs themes, %d to %d theme names or auto", n.ID, minSwitchThemes, maxSwitchThemes)
	}
	seen := map[string]bool{}
	for _, t := range themes {
		if t != ThemeAuto && !themeName.MatchString(t) {
			return invalidf("node %q: theme %q: auto, or a lower-case letter, then letters, digits and -, at most 32", n.ID, t)
		}
		if seen[t] {
			return invalidf("node %q: theme %q is listed twice", n.ID, t)
		}
		seen[t] = true
	}
	if raw, ok := n.Props["label"]; ok {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return invalidf("node %q: label must be a string", n.ID)
		}
	}
	return nil
}

// valueThemeSwitch takes one of the node's own themes. Whether the design
// has it is the intake's check: the design is not the tree's.
func valueThemeSwitch(n *Node, v json.RawMessage) error {
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return invalidf("node %q: a theme_switch sends a theme name", n.ID)
	}
	if !contains(SwitchThemes(n), s) {
		return invalidf("node %q: %q is not one of its themes", n.ID, s)
	}
	return nil
}

// ThemeSwitchNode is node's theme switch in t, and whether node is one.
func ThemeSwitchNode(t Tree, node string) (*Node, bool) {
	if t.Root == nil {
		return nil, false
	}
	n, _ := find(t.Root, node)
	if n == nil || n.Type != ThemeSwitchType {
		return nil, false
	}
	return n, true
}

// CheckThemeSwitches holds t's theme switches to the design d: each theme a
// switch lists is auto or one of d's. With no design, a switch has nothing
// to switch and is refused no_design. The Surface tool runs it whenever the
// tree or the design changes, so the agent learns at once; the page and the
// intake hold a tap to the stored design again, since a prepared reaction
// can change the tree without the tool.
func CheckThemeSwitches(t Tree, d *DesignState) error {
	if t.Root == nil {
		return nil
	}
	var err error
	walk(t.Root, nil, func(n, _ *Node) bool {
		if n.Type != ThemeSwitchType {
			return true
		}
		if d == nil {
			err = designErrorf(DesignCodeNoDesign, "node %q: a theme_switch switches the surface's design, and the surface has none: set one (design on open or render, or op=design)", n.ID)
			return false
		}
		for _, th := range SwitchThemes(n) {
			if th == ThemeAuto {
				continue
			}
			if _, ok := d.Resolved.Themes[th]; !ok {
				err = designErrorf(DesignCodeUnknownTheme, "node %q: the design has no theme %q: one of auto, %s", n.ID, th, strings.Join(d.Resolved.ThemeOrder, ", "))
				return false
			}
		}
		return true
	})
	return err
}

// PersonTheme is the design d with the person's pick from node's switch
// applied, set_by person, one revision up: refused when the pick is not
// one of the switch's themes or the design's (or auto).
func PersonTheme(t Tree, node string, d DesignState, theme string) (DesignState, error) {
	n, ok := ThemeSwitchNode(t, node)
	if !ok {
		return DesignState{}, invalidf("node %q is not a theme_switch", node)
	}
	if !contains(SwitchThemes(n), theme) {
		return DesignState{}, designErrorf(DesignCodeUnknownTheme, "node %q: %q is not one of its themes", node, theme)
	}
	next, err := d.WithTheme(theme, SetByPerson)
	if err != nil {
		return DesignState{}, fmt.Errorf("node %q: %w", node, err)
	}
	return next, nil
}
