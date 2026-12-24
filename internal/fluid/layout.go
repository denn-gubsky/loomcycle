package fluid

import (
	"encoding/json"
	"math"
	"unicode/utf8"
)

// Layout of RFC HM Amendment 5, §A5.4: tabs, section, dialog, divider and
// spacer. Switching a tab and folding a section are the page's own; a tab
// switch is sent only when the tabs declare on.change, its value the index.
// A dialog is drawn inside the page, over it, while its open prop is true;
// the person closes it and the page sends dismiss, and the stored tree
// follows (closeDismissedDialog).

// MaxTabs bounds a tabs' panels (§A5.4): past it, a row of tab labels no
// longer fits a phone, and the surface wants another screen.
const MaxTabs = 12

// Layout node types whose page state the snapshot's tap reaches by a part
// of the node, not its middle.
const (
	TypeTabs    = "tabs"
	TypeSection = "section"
	TypeDialog  = "dialog"
)

// requiredText refuses prop unless it is a string of 1 to MaxLabel
// characters.
func requiredText(n *Node, prop, what string) error {
	var s string
	if json.Unmarshal(n.Props[prop], &s) != nil || s == "" || utf8.RuneCountInString(s) > MaxLabel {
		return invalidf("node %q: %s needs a %s, 1 to %d characters", n.ID, what, prop, MaxLabel)
	}
	return nil
}

// optionalText refuses prop when set to anything but a string of at most
// MaxLabel characters.
func optionalText(n *Node, prop string) error {
	raw, ok := n.Props[prop]
	if !ok {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || utf8.RuneCountInString(s) > MaxLabel {
		return invalidf("node %q: a %s's %s must be a string of at most %d characters", n.ID, n.Type, prop, MaxLabel)
	}
	return nil
}

// tabIndex reads a panel index: -1 unless it is a whole number 0 to
// MaxTabs-1. The bound comes first, so a huge number never meets int().
func tabIndex(raw json.RawMessage) int {
	var f float64
	if json.Unmarshal(raw, &f) != nil || f < 0 || f >= MaxTabs || f != math.Trunc(f) {
		return -1
	}
	return int(f)
}

// selectedTab is a tabs' starting index: 0 when unset, -1 when it is not a
// panel index.
func selectedTab(n *Node) int {
	raw, ok := n.Props["selected"]
	if !ok {
		return 0
	}
	return tabIndex(raw)
}

// checkTabs holds a tabs to at most MaxTabs panels, each with a label, and
// its selected index to its panels. A tabs with no panel yet (one a patch
// fills) may select only 0.
func checkTabs(n *Node) error {
	if len(n.Children) > MaxTabs {
		return invalidf("node %q: a tabs has at most %d panels, not %d", n.ID, MaxTabs, len(n.Children))
	}
	for _, c := range n.Children {
		if c.Type == "sound" {
			return invalidf("node %q: a sound is drawn as nothing, so it cannot be a panel of a tabs; put %q beside the tabs", n.ID, c.ID)
		}
		if err := requiredText(c, "label", "each panel of a tabs"); err != nil {
			return invalidf("node %q: panel %q of a tabs needs a label, 1 to %d characters", n.ID, c.ID, MaxLabel)
		}
	}
	if err := optionalText(n, "label"); err != nil {
		return err
	}
	if s := selectedTab(n); s < 0 || (s > 0 && s >= len(n.Children)) {
		return invalidf("node %q: a tabs' selected is the index of one of its %d panels", n.ID, len(n.Children))
	}
	return nil
}

// valueTabs is a tabs' change: the index of the panel the person chose.
func valueTabs(n *Node, v json.RawMessage) error {
	if i := tabIndex(v); i < 0 || i >= len(n.Children) {
		return invalidf("node %q: a tabs sends the index of one of its %d panels", n.ID, len(n.Children))
	}
	return nil
}

// tabLabel is the label of a tabs' panel the value names, for the event's
// value_label; "" when the value names none.
func tabLabel(n *Node, v json.RawMessage) string {
	if valueTabs(n, v) != nil {
		return ""
	}
	return propText(n.Children[tabIndex(v)], "label")
}

func checkSection(n *Node) error {
	if err := requiredText(n, "title", "a section"); err != nil {
		return err
	}
	return checkBool(n, "open")
}

func checkDialog(n *Node) error {
	if err := optionalText(n, "title"); err != nil {
		return err
	}
	return checkBool(n, "open")
}

// checkSteps refuses prop unless it is a whole number of steps of the
// design's space unit, 0 to MaxNodeSteps, as gap and pad are.
func checkSteps(prop string) func(n *Node) error {
	return func(n *Node) error {
		raw, ok := n.Props[prop]
		if !ok {
			return nil
		}
		return designSteps(n, prop, raw)
	}
}

// dialogOpen reports whether a dialog's stored open prop is true.
func dialogOpen(n *Node) bool {
	var b bool
	_ = json.Unmarshal(n.Props["open"], &b)
	return b
}

// closeDismissedDialog is D30 (Q7): a dialog the person closed is closed in
// the stored tree before its dismiss is published. When the event's then
// leaves the dialog there and open, the core adds the close: the page has
// already closed it, and a later redraw or reload must not open it again
// unasked. ops are the then's (nil for none); the answer is the patch to
// apply, nil when nothing is to change.
func closeDismissedDialog(t Tree, dialog string, ops []PatchOp, lim Limits) []PatchOp {
	after := t
	if len(ops) > 0 {
		next, err := apply(t, Command{Fluid: Version, Kind: KindPatch, Ops: ops}, lim)
		if err != nil {
			// The then no longer applies (React skips it); the close
			// alone still does.
			ops = nil
		} else {
			after = next
		}
	}
	if n := FindNode(after, dialog); n != nil && dialogOpen(n) {
		closing := PatchOp{Op: PatchUpdate, ID: dialog, Props: map[string]json.RawMessage{"open": json.RawMessage("false")}}
		return append(append([]PatchOp{}, ops...), closing)
	}
	return ops
}

// SnapshotTapPart is where a snapshot's tap on node id lands when a part of
// a layout node is what a person taps (RFC IE §4.9 over §A5.4): a panel of
// a tabs is reached by its tab, so the tap lands on the tabs' tab at the
// panel's index; a section by its title row (summary); a dialog by its
// close button (close); a gallery's image by the button of its tile, which
// enlarges it (tile). ok is false for any other node: the tap lands on
// the node itself.
func SnapshotTapPart(t Tree, id string) (node, part string, index int, ok bool) {
	if t.Root == nil {
		return "", "", 0, false
	}
	n, parent := find(t.Root, id)
	switch {
	case n == nil:
		return "", "", 0, false
	case n.Type == TypeSection:
		return id, "summary", 0, true
	case n.Type == TypeDialog:
		return id, "close", 0, true
	case parent != nil && parent.Type == TypeTabs:
		return parent.ID, "tab", indexOf(parent, n), true
	case parent != nil && parent.Type == TypeGallery:
		return parent.ID, "tile", indexOf(parent, n), true
	}
	return "", "", 0, false
}
