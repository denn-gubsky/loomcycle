package fluid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Effects (RFC IR Amendment 2, §11): a short list of things the page plays
// once, started by a person's gesture ("effects" on an on entry) or by a
// change in the surface's data ("when" on a node). Each item names a node of
// the same tree; the model writes no keyframes, addresses or CSS. The page
// plays them by itself: they add nothing to an event, and the core only
// checks them.
//
// The targets are checked for the nodes a command writes, against the tree
// it makes, and not again: when a person's prepared reaction or a later patch
// takes a target away, the effects on it go too (dropLostEffects), and
// nothing is refused for it.

const (
	PropWhen = "when"
	// MaxEffects bounds one list.
	MaxEffects = 8
	// MaxEffectDelayMS bounds an item's delay_ms.
	MaxEffectDelayMS = 5000
	// MaxNodeTriggers and MaxTreeTriggers bound the when entries.
	MaxNodeTriggers = 2
	MaxTreeTriggers = 16
)

// Effect is one item of a list: a node's attention preset (motion.go).
type Effect struct {
	Motion    string `json:"motion"`
	Attention string `json:"attention"`
	DelayMS   int    `json:"delay_ms,omitempty"`
}

// Trigger is one entry of a node's when.
type Trigger struct {
	Path    string          `json:"path"`
	On      string          `json:"on"`
	Value   json.RawMessage `json:"value,omitempty"`
	Effects []Effect        `json:"effects"`
}

var triggerWords = []string{"change", "rise", "fall", "equals"}

// parseEffects reads a list of effects.
func parseEffects(raw json.RawMessage) ([]Effect, error) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || len(items) == 0 || len(items) > MaxEffects {
		return nil, fmt.Errorf("effects is a list of 1 to %d effects", MaxEffects)
	}
	out := make([]Effect, 0, len(items))
	for i, item := range items {
		var keys map[string]json.RawMessage
		_ = json.Unmarshal(item, &keys)
		if _, ok := keys["lottie"]; ok {
			return nil, fmt.Errorf("effect %d: there is no lottie node yet; use motion", i)
		}
		var e Effect
		if err := decodeOnly(item, &e, "motion", "attention", "delay_ms"); err != nil {
			return nil, fmt.Errorf("effect %d must be {motion: <node id>, attention, delay_ms?}: %v", i, err)
		}
		if !idPattern.MatchString(e.Motion) {
			return nil, fmt.Errorf("effect %d: motion is the id of the node to move", i)
		}
		if words := motionWords["attention"]; !contains(words, e.Attention) {
			return nil, fmt.Errorf("effect %d: attention must be one of %s", i, strings.Join(words, ", "))
		}
		if e.DelayMS < 0 || e.DelayMS > MaxEffectDelayMS {
			return nil, fmt.Errorf("effect %d: delay_ms is 0 to %d", i, MaxEffectDelayMS)
		}
		out = append(out, e)
	}
	return out, nil
}

// decodeOnly decodes one JSON object, refusing any key but keys. They are
// compared exactly: the page reads them so, and the decoder would take
// another case.
func decodeOnly(raw json.RawMessage, dst any, keys ...string) error {
	var have map[string]json.RawMessage
	_ = json.Unmarshal(raw, &have)
	for _, k := range sortedKeys(have) {
		if !contains(keys, k) {
			return fmt.Errorf("unknown field %q", k)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return fmt.Errorf("%s may not be %s", te.Field, te.Value)
	}
	return err
}

// nodeTriggers reads a node's when, nil when it has none. An x- component's
// props are its own.
func nodeTriggers(n *Node) ([]Trigger, error) {
	raw, ok := n.Props[PropWhen]
	if _, custom := ComponentName(n.Type); !ok || isNull(raw) || custom {
		return nil, nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || len(items) == 0 || len(items) > MaxNodeTriggers {
		return nil, invalidf("node %q: when is a list of 1 to %d of {path, on, value?, effects}", n.ID, MaxNodeTriggers)
	}
	var out []Trigger
	for i, item := range items {
		var w struct {
			Path    string          `json:"path"`
			On      string          `json:"on"`
			Value   json.RawMessage `json:"value"`
			Effects json.RawMessage `json:"effects"`
		}
		if err := decodeOnly(item, &w, "path", "on", "value", "effects"); err != nil {
			return nil, invalidf("node %q: when %d must be {path, on, value?, effects}: %v", n.ID, i, err)
		}
		if !strings.HasPrefix(w.Path, "/") {
			return nil, invalidf("node %q: when %d: path is a JSON Pointer into the data, such as /score", n.ID, i)
		}
		if _, err := ParsePointer(w.Path); err != nil {
			return nil, invalidf("node %q: when %d: path: %v", n.ID, i, err)
		}
		if !contains(triggerWords, w.On) {
			return nil, invalidf("node %q: when %d: on must be one of %s", n.ID, i, strings.Join(triggerWords, ", "))
		}
		if w.On == "equals" {
			var v any
			_ = json.Unmarshal(w.Value, &v)
			switch v.(type) {
			case string, float64, bool:
			default:
				return nil, invalidf("node %q: when %d: equals needs a value, a string, number or boolean", n.ID, i)
			}
		} else if len(w.Value) > 0 {
			return nil, invalidf("node %q: when %d: only equals takes a value", n.ID, i)
		}
		effects, err := parseEffects(w.Effects)
		if err != nil {
			return nil, invalidf("node %q: when %d: %v", n.ID, i, err)
		}
		out = append(out, Trigger{Path: w.Path, On: w.On, Value: w.Value, Effects: effects})
	}
	return out, nil
}

// checkEffects checks the effects command c wrote into root: each when, those
// of prepared reactions too, and that every effect names a node of root. (An
// on entry's list was read with the entry; the targets of a reaction's nodes
// are not known before it is applied.) was is the tree before, as in
// checkMotions.
func checkEffects(was, root *Node, c Command) error {
	ids := idsOf(root)
	written := writtenNodes(root, c)
	for _, n := range written {
		ts, err := nodeTriggers(n)
		if err != nil {
			return err
		}
		lists := map[string][]Effect{}
		for g, h := range n.On {
			lists["on "+g] = h.Effects
		}
		for i, t := range ts {
			lists[fmt.Sprintf("when %d", i)] = t.Effects
		}
		for _, where := range sortedKeys(lists) {
			for _, e := range lists[where] {
				if !ids[e.Motion] {
					return invalidf("node %q: %s: an effect names node %q, which is not in the tree", n.ID, where, e.Motion)
				}
			}
		}
	}
	err := eachThenNode(root, written, func(n *Node) error {
		_, err := nodeTriggers(n)
		return err
	})
	if err != nil {
		return err
	}
	triggers := func(root *Node) int {
		return countNodes(root, func(n *Node) int { ts, _ := nodeTriggers(n); return len(ts) })
	}
	if n := triggers(root); n > MaxTreeTriggers && n > triggers(was) {
		return invalidf("the tree has %d when entries, over %d", n, MaxTreeTriggers)
	}
	return nil
}

func idsOf(root *Node) map[string]bool {
	ids := map[string]bool{}
	walk(root, nil, func(n, _ *Node) bool { ids[n.ID] = true; return true })
	return ids
}

// dropLostEffects takes out of root the effects whose node it no longer has.
// Left in, they would play nothing, and would tell a person the id of a node
// that was hidden from them while it was there.
// What a then holds stays as written, as it names what is there when it
// runs: an op in one may go on naming a node that is gone.
func dropLostEffects(root *Node) {
	ids := idsOf(root)
	walk(root, nil, func(n, _ *Node) bool {
		keepEffects(n, func(id string) bool { return ids[id] })
		return true
	})
}

// keepEffects leaves n only the effects whose node keep keeps. A when that
// does not read (a tree stored before it was a prop) is taken out: it plays
// nothing, and what it names cannot be told.
func keepEffects(n *Node, keep func(id string) bool) {
	kept := func(effects []Effect) []Effect {
		var out []Effect
		for _, e := range effects {
			if keep(e.Motion) {
				out = append(out, e)
			}
		}
		return out
	}
	for g, h := range n.On {
		if len(h.Effects) > 0 {
			h.Effects = kept(h.Effects)
			h.Share = h.Share && len(h.Effects) > 0
			n.On[g] = h
		}
	}
	ts, err := nodeTriggers(n)
	if err == nil && len(ts) == 0 {
		return
	}
	var left []Trigger
	for _, t := range ts {
		if t.Effects = kept(t.Effects); len(t.Effects) > 0 {
			left = append(left, t)
		}
	}
	// The map is copied: a filtered view shares it with the stored tree.
	props := make(map[string]json.RawMessage, len(n.Props))
	for k, v := range n.Props {
		if k != PropWhen {
			props[k] = v
		}
	}
	if len(left) > 0 {
		props[PropWhen], _ = json.Marshal(left)
	}
	n.Props = props
}

// ErrEffectTarget is an effect whose node the tree does not have.
var ErrEffectTarget = errors.New("fluid: no such effect target")

// EffectsFor reads a list of effects sent to a surface that shows t.
func EffectsFor(t Tree, raw json.RawMessage) ([]Effect, error) {
	effects, err := parseEffects(raw)
	if err != nil {
		return nil, invalidf("%v", err)
	}
	for _, e := range effects {
		if FindNode(t, e.Motion) == nil {
			return nil, fmt.Errorf("%w: %q", ErrEffectTarget, e.Motion)
		}
	}
	return effects, nil
}

// SharedEffects are the effects node's event name plays on other people's
// pages; none unless the entry says share.
func SharedEffects(t Tree, node, name string) []Effect {
	n := FindNode(t, node)
	if n == nil {
		return nil
	}
	h, ok := handlerFor(n, name)
	if !ok || !h.Share {
		return nil
	}
	return h.Effects
}

// ShownEffects are those of effects whose node v sees in t.
func ShownEffects(t Tree, v Viewer, effects []Effect) []Effect {
	shown := VisibleTree(t, v)
	var out []Effect
	for _, e := range effects {
		if FindNode(shown, e.Motion) != nil {
			out = append(out, e)
		}
	}
	return out
}
