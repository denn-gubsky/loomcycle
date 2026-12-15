package fluid

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxLabel bounds the display text an event carries, as a title is bounded.
const MaxLabel = 200

// EventLabels is the text the person saw where they acted: the node's own
// label (a text_input's placeholder when it has none) and, for choices, the
// labels of the options they picked, joined by ", "; for tabs, the label of
// the panel they chose. A client reads the
// event, not the tree, so without them it can say only "choose · true"
// where the person pressed "Yes". Each is one plain line of at most
// MaxLabel characters, or empty when the tree gives none.
func EventLabels(t Tree, node string, value json.RawMessage) (label, valueLabel string) {
	if t.Root == nil {
		return "", ""
	}
	n, _ := find(t.Root, node)
	if n == nil {
		return "", ""
	}
	label = propText(n, "label")
	if label == "" && n.Type == "text_input" {
		label = propText(n, "placeholder")
	}
	switch n.Type {
	case "choices":
		valueLabel = pickedLabels(n, value)
	case TypeTabs:
		valueLabel = tabLabel(n, value)
	case TypeList:
		valueLabel = actionLabel(n, value)
	}
	return label, valueLabel
}

func propText(n *Node, key string) string {
	var s string
	if json.Unmarshal(n.Props[key], &s) != nil {
		return ""
	}
	return oneLine(s)
}

// pickedLabels names the options a choices value picked, in the order
// picked; an option with no label is left out.
func pickedLabels(n *Node, v json.RawMessage) string {
	var opts []struct {
		Value json.RawMessage `json:"value"`
		Label string          `json:"label"`
	}
	if json.Unmarshal(n.Props["options"], &opts) != nil {
		return ""
	}
	picked := []json.RawMessage{v}
	if multiple(n) {
		picked = nil
		if json.Unmarshal(v, &picked) != nil {
			return ""
		}
	}
	// A checked value picks each option at most once; anything longer was
	// never a value the check passed, so it names nothing.
	if len(picked) > len(opts) || len(picked) > MaxOptions {
		return ""
	}
	var names []string
	length := 0
	for _, p := range picked {
		if length >= MaxLabel {
			break
		}
		for _, o := range opts {
			if sameJSON(o.Value, p) {
				if l := oneLine(o.Label); l != "" {
					names = append(names, l)
					length += utf8.RuneCountInString(l) + 2
				}
				break
			}
		}
	}
	return oneLine(strings.Join(names, ", "))
}

// oneLine makes s one plain line: control and format characters (bidi
// overrides, zero-width marks) and line breaks become spaces, runs of space
// fold, and it is cut to MaxLabel characters. A client writes it beside its
// own text ("You chose: …"), where a bidi override would reorder that too.
func oneLine(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}), " ")
	if utf8.RuneCountInString(s) <= MaxLabel {
		return s
	}
	r := []rune(s)
	return strings.TrimRight(string(r[:MaxLabel]), " ")
}
