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

// Effect is one item of a list: a node's attention preset (motion.go), the
// sound of a sound node (sound.go), or a lottie node (lottie.go) played or
// stopped.
type Effect struct {
	Motion    string `json:"motion,omitempty"`
	Attention string `json:"attention,omitempty"`
	Sound     string `json:"sound,omitempty"`
	// Volume is a sound item's own, nil for its node's.
	Volume  *float64 `json:"volume,omitempty"`
	DelayMS int      `json:"delay_ms,omitempty"`
	Lottie  string   `json:"lottie,omitempty"`
	// Segment is the part of the file to play, a marker's name or
	// [from, to] in frames; the whole of it when absent.
	Segment json.RawMessage `json:"segment,omitempty"`
	Loop    bool            `json:"loop,omitempty"`
	// Speed is nil for the node's own.
	Speed *float64 `json:"speed,omitempty"`
	Stop  bool     `json:"stop,omitempty"`
}

// Target is the id of the node e plays.
func (e Effect) Target() string {
	if e.Sound != "" {
		return e.Sound
	}
	if e.Lottie != "" {
		return e.Lottie
	}
	return e.Motion
}

// HasSound reports whether effects plays a sound.
func HasSound(effects []Effect) bool {
	for _, e := range effects {
		if e.Sound != "" {
			return true
		}
	}
	return false
}

// lostTarget says why e has nothing to play in a tree whose nodes are types,
// "" when it has.
func (e Effect) lostTarget(types map[string]string) string {
	switch t, ok := types[e.Target()]; {
	case !ok:
		return fmt.Sprintf("node %q, which is not in the tree", e.Target())
	case e.Lottie != "" && t != TypeLottie:
		return fmt.Sprintf("node %q as a lottie, and it is a %s", e.Lottie, t)
	case e.Sound != "" && t != TypeSound:
		return fmt.Sprintf("node %q as a sound, and it is a %s", e.Sound, t)
	}
	return ""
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
		var e Effect
		if _, ok := keys["lottie"]; ok {
			var err error
			if e, err = parseLottieEffect(item); err != nil {
				return nil, fmt.Errorf("effect %d %v", i, err)
			}
		} else if _, ok := keys["sound"]; ok {
			if err := decodeOnly(item, &e, "sound", "volume", "delay_ms"); err != nil {
				return nil, fmt.Errorf("effect %d must be {sound: <node id>, volume?, delay_ms?}: %v", i, err)
			}
			if !idPattern.MatchString(e.Sound) {
				return nil, fmt.Errorf("effect %d: sound is the id of a sound node", i)
			}
			if e.Volume != nil && (*e.Volume < 0 || *e.Volume > 1) {
				return nil, fmt.Errorf("effect %d: %v", i, volumeError{})
			}
		} else {
			if err := decodeOnly(item, &e, "motion", "attention", "delay_ms"); err != nil {
				return nil, fmt.Errorf("effect %d must be {motion: <node id>, attention, delay_ms?}, {sound: <node id>, volume?, delay_ms?} or {lottie: <node id>, segment?, loop?, speed?, delay_ms?}: %v", i, err)
			}
			if !idPattern.MatchString(e.Motion) {
				return nil, fmt.Errorf("effect %d: motion is the id of the node to move", i)
			}
			if words := motionWords["attention"]; !contains(words, e.Attention) {
				return nil, fmt.Errorf("effect %d: attention must be one of %s", i, strings.Join(words, ", "))
			}
		}
		if e.DelayMS < 0 || e.DelayMS > MaxEffectDelayMS {
			return nil, fmt.Errorf("effect %d: delay_ms is 0 to %d", i, MaxEffectDelayMS)
		}
		out = append(out, e)
	}
	return out, nil
}

// maxMarkerName bounds a segment's marker, as media.CheckLottie does a
// file's.
const maxMarkerName = 200

// parseLottieEffect reads {lottie, segment?, loop?, speed?, delay_ms?} or
// {lottie, stop: true, delay_ms?}. The refusal follows "effect <n> ".
func parseLottieEffect(item json.RawMessage) (Effect, error) {
	var e Effect
	if err := decodeOnly(item, &e, "lottie", "segment", "loop", "speed", "stop", "delay_ms"); err != nil {
		return e, fmt.Errorf("must be {lottie: <node id>, segment?, loop?, speed?, delay_ms?} or {lottie: <node id>, stop: true}: %v", err)
	}
	if !idPattern.MatchString(e.Lottie) {
		return e, errors.New("names no node: lottie is the id of a lottie node")
	}
	if isNull(e.Segment) {
		e.Segment = nil
	}
	if e.Stop && (e.Segment != nil || e.Loop || e.Speed != nil) {
		return e, errors.New("stops the animation, so it takes no segment, loop or speed")
	}
	if e.Speed != nil && !lottieSpeed(*e.Speed) {
		return e, fmt.Errorf("is refused: %v", speedError{})
	}
	if e.Segment != nil {
		var marker string
		var frames []float64
		named := json.Unmarshal(e.Segment, &marker) == nil && marker != "" && len(marker) <= maxMarkerName
		ranged := json.Unmarshal(e.Segment, &frames) == nil && len(frames) == 2 && frames[0] != frames[1]
		if !named && !ranged {
			return e, errors.New("is refused: segment is the name of a marker in the file, or [from, to], two different frames")
		}
	}
	return e, nil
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
	types := typesOf(root)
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
				if lost := e.lostTarget(types); lost != "" {
					return invalidf("node %q: %s: an effect names %s", n.ID, where, lost)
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

// typesOf is each node's type by its id.
func typesOf(root *Node) map[string]string {
	types := map[string]string{}
	walk(root, nil, func(n, _ *Node) bool { types[n.ID] = n.Type; return true })
	return types
}

// dropLostEffects takes out of root the effects whose node it no longer has.
// Left in, they would play nothing, and would tell a person the id of a node
// that was hidden from them while it was there.
// What a then holds stays as written, as it names what is there when it
// runs: an op in one may go on naming a node that is gone.
func dropLostEffects(root *Node) {
	types := typesOf(root)
	walk(root, nil, func(n, _ *Node) bool {
		keepEffects(n, func(e Effect) bool { return e.lostTarget(types) == "" })
		return true
	})
}

// keepEffects leaves n only the effects keep keeps. A when that
// does not read (a tree stored before it was a prop) is taken out: it plays
// nothing, and what it names cannot be told.
func keepEffects(n *Node, keep func(Effect) bool) {
	kept := func(effects []Effect) []Effect {
		var out []Effect
		for _, e := range effects {
			if keep(e) {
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
	types := map[string]string{}
	if t.Root != nil {
		types = typesOf(t.Root)
	}
	for _, e := range effects {
		if lost := e.lostTarget(types); lost != "" {
			return nil, fmt.Errorf("%w: an effect names %s", ErrEffectTarget, lost)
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
		if FindNode(shown, e.Target()) != nil {
			out = append(out, e)
		}
	}
	return out
}
