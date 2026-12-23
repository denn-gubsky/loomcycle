package fluid

import (
	"encoding/json"
	"strings"
)

// Motion on a node (RFC IR §4.8). Any catalog node may carry "motion", whose
// words come from fixed lists: the page draws each with the design's motion
// tokens, and the model writes no keyframes, durations or CSS.
//
//   - enter: how the node comes in when it first appears;
//   - attention: played once each time the value of cue changes;
//   - cue: a string, number or boolean, or a JSON Pointer into the data
//     model (a string starting with /), so a feed can draw the eye;
//   - loop: for as long as the node is shown.
//
// An x- component's props are its own, "motion" among them, so it is not
// read there.
const (
	PropMotion = "motion"
	// MaxLoops bounds the looping nodes of one tree.
	MaxLoops = 8
	// MaxCueLength bounds a cue that is a plain string.
	MaxCueLength = 64
)

var motionWords = map[string][]string{
	"enter":     {"fade", "rise", "drop", "scale", "none"},
	"attention": {"pulse", "shake", "glow"},
	"loop":      {"spin", "bob", "breathe", "none"},
}

// checkMotions checks the motion that command c wrote into root: a tree
// stored before motion was read may carry any value there, and neither the
// agent's patch of another node nor a person's gesture may be refused for it.
// was is the tree before: prepared reactions may have taken it over a bound,
// which only a command that goes further is refused for.
func checkMotions(was, root *Node, c Command) error {
	check := func(n *Node) error {
		_, err := checkMotion(n)
		return err
	}
	written := writtenNodes(root, c)
	for _, n := range written {
		if err := check(n); err != nil {
			return err
		}
	}
	if err := eachThenNode(root, written, check); err != nil {
		return err
	}
	loops := func(root *Node) int {
		return countNodes(root, func(n *Node) int {
			if loop, err := checkMotion(n); err == nil && loop {
				return 1
			}
			return 0
		})
	}
	if n := loops(root); n > MaxLoops && n > loops(was) {
		return invalidf("the tree has %d nodes with motion.loop, over %d", n, MaxLoops)
	}
	return nil
}

// countNodes sums of over root's nodes; root may be nil.
func countNodes(root *Node, of func(*Node) int) int {
	sum := 0
	if root != nil {
		walk(root, nil, func(n, _ *Node) bool { sum += of(n); return true })
	}
	return sum
}

// eachThenNode calls check for what the prepared reactions of nodes write:
// the nodes they add and what they update of others, and so on for the
// reactions those carry. root is the tree they are sent with. An update of a
// node neither has is passed over: whether its props are ours or a custom
// component's own is not known.
func eachThenNode(root *Node, nodes []*Node, check func(*Node) error) error {
	for _, holder := range nodes {
		for _, g := range sortedKeys(holder.On) {
			var wrote []*Node
			for _, op := range holder.On[g].Then {
				if op.Node != nil {
					walk(op.Node, nil, func(n, _ *Node) bool { wrote = append(wrote, n); return true })
					continue
				}
				if op.Op != PatchUpdate {
					continue
				}
				n, _ := find(root, op.ID)
				for _, w := range wrote {
					if w.ID == op.ID {
						n = w
					}
				}
				if n == nil {
					continue
				}
				u := &Node{ID: n.ID, Type: n.Type, Props: op.Props}
				if raw, ok := op.Props["on"]; ok && !isNull(raw) {
					// The op's own check has read it once already.
					u.On, _ = parseHandlers(raw, op.ID, 1)
				}
				wrote = append(wrote, u)
			}
			for _, n := range wrote {
				if err := check(n); err != nil {
					return err
				}
			}
			if err := eachThenNode(root, wrote, check); err != nil {
				return err
			}
		}
	}
	return nil
}

// writtenNodes are the nodes of root that command c wrote: all of them for
// a render; for a patch those its ops sent, and of a node they updated the
// props they set, as the patch leaves them.
func writtenNodes(root *Node, c Command) []*Node {
	var out []*Node
	all := func(n, _ *Node) bool { out = append(out, n); return true }
	if c.Kind == KindRender {
		walk(root, nil, all)
		return out
	}
	for _, op := range c.Ops {
		// A later op may have taken the node away, or replaced it.
		if op.Node != nil {
			if n, _ := find(root, op.Node.ID); n != nil {
				walk(n, nil, all)
			}
			continue
		}
		n, _ := find(root, op.ID)
		if op.Op != PatchUpdate || n == nil {
			continue
		}
		u := &Node{ID: n.ID, Type: n.Type, Props: map[string]json.RawMessage{}}
		for k := range op.Props {
			if k == "on" {
				u.On = n.On
			} else if v, ok := n.Props[k]; ok {
				u.Props[k] = v
			}
		}
		out = append(out, u)
	}
	return out
}

// checkMotion checks one node's motion and reports whether it loops.
func checkMotion(n *Node) (bool, error) {
	raw, ok := n.Props[PropMotion]
	if _, custom := ComponentName(n.Type); !ok || isNull(raw) || custom {
		return false, nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false, invalidf("node %q: motion is an object of enter, attention, cue and loop", n.ID)
	}
	word := map[string]string{}
	for _, k := range sortedKeys(m) {
		if isNull(m[k]) {
			continue
		}
		if k == "cue" {
			if err := checkCue(n, m[k]); err != nil {
				return false, err
			}
			word[k] = k
			continue
		}
		words, ok := motionWords[k]
		if !ok {
			return false, invalidf("node %q: motion has no %q; it takes enter, attention, cue and loop", n.ID, k)
		}
		var s string
		if json.Unmarshal(m[k], &s) != nil || !contains(words, s) {
			return false, invalidf("node %q: motion.%s must be one of %s", n.ID, k, strings.Join(words, ", "))
		}
		word[k] = s
	}
	if word["attention"] != "" && word["cue"] == "" {
		return false, invalidf("node %q: motion.attention plays when motion.cue changes: give a cue, and change it to play", n.ID)
	}
	return word["loop"] != "" && word["loop"] != "none", nil
}

func checkCue(n *Node, raw json.RawMessage) error {
	var v any
	_ = json.Unmarshal(raw, &v)
	switch c := v.(type) {
	case float64, bool:
		return nil
	case string:
		if strings.HasPrefix(c, "/") {
			if _, err := ParsePointer(c); err != nil {
				return invalidf("node %q: motion.cue: %v", n.ID, err)
			}
			return nil
		}
		if len(c) <= MaxCueLength {
			return nil
		}
	}
	return invalidf("node %q: motion.cue is a number, a boolean, a string of at most %d bytes, or a JSON Pointer into the data", n.ID, MaxCueLength)
}
