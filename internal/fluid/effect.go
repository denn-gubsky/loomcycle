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
// it makes, and not again: a person's prepared reaction may take a target
// away, and the agent's next patch, which knows nothing of that, must not be
// refused for it. An item whose target is gone plays nothing.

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
		if err := decodeOnly(item, &e); err != nil {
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

// decodeOnly decodes one JSON object, refusing a key dst does not have.
func decodeOnly(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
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
		if err := decodeOnly(item, &w); err != nil {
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
// are not known before it is applied.)
func checkEffects(root *Node, c Command) error {
	ids := map[string]bool{}
	for _, id := range NodeIDs(Tree{Root: root}) {
		ids[id] = true
	}
	targets := func(n *Node, where string, effects []Effect) error {
		for _, e := range effects {
			if !ids[e.Motion] {
				return invalidf("node %q: %s: an effect names node %q, which is not in the tree", n.ID, where, e.Motion)
			}
		}
		return nil
	}
	written, wrote := writtenNodes(root, c), false
	for _, n := range written {
		for _, g := range sortedKeys(n.On) {
			if err := targets(n, "on "+g, n.On[g].Effects); err != nil {
				return err
			}
		}
		ts, err := nodeTriggers(n)
		if err != nil {
			return err
		}
		for _, t := range ts {
			wrote = true
			if err := targets(n, "when", t.Effects); err != nil {
				return err
			}
		}
	}
	err := eachThenNode(root, written, func(n *Node) error {
		_, err := nodeTriggers(n)
		return err
	})
	if err != nil || !wrote {
		return err
	}
	count := 0
	walk(root, nil, func(n, _ *Node) bool {
		ts, _ := nodeTriggers(n)
		count += len(ts)
		return true
	})
	if count > MaxTreeTriggers {
		return invalidf("the tree has %d when entries, over %d", count, MaxTreeTriggers)
	}
	return nil
}

// shownEffects are the effects whose target is not hidden, so a person's
// copy of the tree names no node they do not see.
func shownEffects(effects []Effect, hidden map[string]bool) []Effect {
	var out []Effect
	for _, e := range effects {
		if !hidden[e.Motion] {
			out = append(out, e)
		}
	}
	return out
}

// shownProps are n's props with its when held to shownEffects. A when that
// does not read (a tree stored before it was a prop) is left out. The props
// themselves are never changed: the stored tree shares them.
func shownProps(n *Node, hidden map[string]bool) map[string]json.RawMessage {
	if _, ok := n.Props[PropWhen]; !ok {
		return n.Props
	}
	if _, custom := ComponentName(n.Type); custom {
		return n.Props
	}
	props := make(map[string]json.RawMessage, len(n.Props))
	for k, v := range n.Props {
		if k != PropWhen {
			props[k] = v
		}
	}
	ts, _ := nodeTriggers(n)
	var shown []Trigger
	for _, t := range ts {
		if t.Effects = shownEffects(t.Effects, hidden); len(t.Effects) > 0 {
			shown = append(shown, t)
		}
	}
	if len(shown) > 0 {
		props[PropWhen], _ = json.Marshal(shown)
	}
	return props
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

// ShowsEffects reports whether v sees, in t, every node effects name.
func ShowsEffects(t Tree, v Viewer, effects []Effect) bool {
	shown := VisibleTree(t, v)
	for _, e := range effects {
		if FindNode(shown, e.Motion) == nil {
			return false
		}
	}
	return true
}
