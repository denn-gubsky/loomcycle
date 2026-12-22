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
func checkMotions(root *Node, c Command) error {
	wrote := false
	for _, n := range writtenNodes(root, c) {
		if raw, ok := n.Props[PropMotion]; ok && !isNull(raw) {
			if _, err := checkMotion(n); err != nil {
				return err
			}
			wrote = true
		}
	}
	err := eachThenNode(root, writtenNodes(root, c), func(n *Node) error {
		_, err := checkMotion(n)
		return err
	})
	if err != nil {
		return err
	}
	if !wrote {
		return nil
	}
	loops := 0
	walk(root, nil, func(n, _ *Node) bool {
		if loop, err := checkMotion(n); err == nil && loop {
			loops++
		}
		return true
	})
	if loops > MaxLoops {
		return invalidf("the tree has %d nodes with motion.loop, over %d", loops, MaxLoops)
	}
	return nil
}

// eachThenNode calls check for what the prepared reactions of nodes write:
// the nodes they add and what they update of others, and so on for the
// reactions those carry. root is the tree they are sent with.
func eachThenNode(root *Node, nodes []*Node, check func(*Node) error) error {
	for _, holder := range nodes {
		for _, g := range sortedKeys(holder.On) {
			for _, op := range holder.On[g].Then {
				var wrote []*Node
				if op.Node != nil {
					walk(op.Node, nil, func(n, _ *Node) bool { wrote = append(wrote, n); return true })
				} else if n := updatedNode(root, op); n != nil {
					wrote = append(wrote, n)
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
	}
	return nil
}

// updatedNode is what an update writes, as a node that carries only that;
// nil for another op. Its type is the node's in root, unknown when a
// reaction adds the node.
func updatedNode(root *Node, op PatchOp) *Node {
	if op.Op != PatchUpdate {
		return nil
	}
	u := &Node{ID: op.ID, Props: op.Props}
	if n, _ := find(root, op.ID); n != nil {
		u.Type = n.Type
	}
	if raw, ok := op.Props["on"]; ok && !isNull(raw) {
		// The op's own check has read it once already.
		u.On, _ = parseHandlers(raw, op.ID, 1)
	}
	return u
}

// writtenNodes are the nodes of root that command c wrote: all of them for
// a render; for a patch those its ops sent, and what they update of a node
// as a node that carries only that.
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
		} else if n := updatedNode(root, op); n != nil {
			out = append(out, n)
		}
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
