package builtin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// The steps a snapshot takes on the page (RFC IE §4.9), and their bounds.
const (
	maxSnapshotTypeText = 2000
	maxSnapshotWaitMS   = 2000
)

// snapshotKeys are the keys a key step may press.
var snapshotKeys = map[string]bool{"Enter": true, "Tab": true, "Escape": true, "ArrowUp": true, "ArrowDown": true, "ArrowLeft": true, "ArrowRight": true, "Space": true}

// snapshotAction is one step as the call gave it, for the result.
type snapshotAction struct {
	kind   string // tap, type, clear, select, key, wait_ms, shot
	target string // the node, or the key
}

// parseSnapshotActions reads the call's actions: each an object with
// exactly one of tap, type, clear, select, key, wait_ms or shot. A select
// names an option by its value; it is found among the options of the
// choices node in the surface's tree, and the driver taps that option. A
// select on a selectable table, and a tap on a list's action or a rating's
// value, name a row by its key among the rows the core holds for the node,
// read from the data model d where the node binds them (RFC HM D31).
func parseSnapshotActions(raw json.RawMessage, t fluid.Tree, d fluid.Data) ([]workspace.SnapshotStep, []snapshotAction, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil, nil
	}
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, nil, fmt.Errorf("actions is a list of steps, each an object")
	}
	if len(list) > workspace.MaxSnapshotActions {
		return nil, nil, fmt.Errorf("at most %d actions", workspace.MaxSnapshotActions)
	}
	var steps []workspace.SnapshotStep
	var echo []snapshotAction
	shots := 0
	for i, m := range list {
		if len(m) != 1 {
			return nil, nil, fmt.Errorf("action %d has %d keys; each is one of tap, type, clear, select, key, wait_ms or shot", i, len(m))
		}
		for k, v := range m {
			step, act, err := snapshotStep(k, v, t, d)
			if err != nil {
				return nil, nil, fmt.Errorf("action %d: %v", i, err)
			}
			if step.Op == "shot" {
				if shots++; shots > workspace.MaxSnapshotShots {
					return nil, nil, fmt.Errorf("at most %d shot steps", workspace.MaxSnapshotShots)
				}
			}
			steps = append(steps, step)
			echo = append(echo, act)
		}
	}
	return steps, echo, nil
}

func snapshotStep(kind string, v json.RawMessage, t fluid.Tree, d fluid.Data) (workspace.SnapshotStep, snapshotAction, error) {
	if kind == "tap" && bytes.HasPrefix(bytes.TrimSpace(v), []byte("{")) {
		return snapshotTapValue(v, t, d)
	}
	nodeName := func() (string, error) {
		var id string
		if json.Unmarshal(v, &id) != nil || id == "" || len(id) > 256 {
			return "", fmt.Errorf("%s takes a node id", kind)
		}
		return id, nil
	}
	switch kind {
	case "tap", "clear":
		id, err := nodeName()
		if err != nil {
			return workspace.SnapshotStep{}, snapshotAction{}, err
		}
		// A layout node is tapped where a person taps it (RFC HM §A5.4): a
		// tabs' panel by its tab, a section by its title row, a dialog by
		// its close button.
		if node, part, index, ok := fluid.SnapshotTapPart(t, id); ok && kind == "tap" {
			return workspace.SnapshotStep{Op: "tap_part", Node: node, Text: part, Index: index}, snapshotAction{kind, id}, nil
		}
		return workspace.SnapshotStep{Op: kind, Node: id}, snapshotAction{kind, id}, nil
	case "type":
		var in struct {
			Node string `json:"node"`
			Text string `json:"text"`
		}
		if err := strictJSON(v, &in); err != nil || in.Node == "" || in.Text == "" {
			return workspace.SnapshotStep{}, snapshotAction{}, fmt.Errorf("type takes {node, text}, the text not empty")
		}
		if utf8.RuneCountInString(in.Text) > maxSnapshotTypeText {
			return workspace.SnapshotStep{}, snapshotAction{}, fmt.Errorf("type's text is at most %d characters", maxSnapshotTypeText)
		}
		// A date field takes its parts one by one, in the order the
		// browser's locale draws them, so the driver needs the value whole
		// and checked: it is the date_input's own form (RFC HM §A5.3).
		if n := fluid.FindNode(t, in.Node); n != nil && n.Type == "date_input" {
			if !fluid.ValidDateValue(t, in.Node, in.Text) {
				return workspace.SnapshotStep{}, snapshotAction{}, fmt.Errorf("type on date_input %q takes a value it may send: YYYY-MM-DD, HH:MM or YYYY-MM-DDTHH:MM by its mode, within its min and max", in.Node)
			}
			return workspace.SnapshotStep{Op: "type_date", Node: in.Node, Text: in.Text}, snapshotAction{kind, in.Node}, nil
		}
		return workspace.SnapshotStep{Op: "type", Node: in.Node, Text: in.Text}, snapshotAction{kind, in.Node}, nil
	case "select":
		var in struct {
			Node  string          `json:"node"`
			Value json.RawMessage `json:"value"`
		}
		if err := strictJSON(v, &in); err != nil || in.Node == "" || len(in.Value) == 0 {
			return workspace.SnapshotStep{}, snapshotAction{}, fmt.Errorf("select takes {node, value}")
		}
		// A selectable table's row is picked by its key (RFC HM §A5.5): the
		// driver clicks the row's own select control, wherever the page's
		// sort has put it.
		if n := fluid.FindNode(t, in.Node); n != nil && n.Type == fluid.TypeTable {
			return snapshotPartStep(t, d, in.Node, in.Value, kind)
		}
		idx, err := choiceIndex(t, in.Node, in.Value)
		if err != nil {
			return workspace.SnapshotStep{}, snapshotAction{}, err
		}
		// A dropdown's options live in a select, not in labels: the driver
		// opens it and picks there (with the multi-select's toggle key for
		// a multiple one), as a person would.
		if fluid.ChoicesDropdown(fluid.FindNode(t, in.Node)) {
			return workspace.SnapshotStep{Op: "pick_option", Node: in.Node, Index: idx}, snapshotAction{kind, in.Node}, nil
		}
		return workspace.SnapshotStep{Op: "tap_option", Node: in.Node, Index: idx}, snapshotAction{kind, in.Node}, nil
	case "key":
		var key string
		if json.Unmarshal(v, &key) != nil || !snapshotKeys[key] {
			return workspace.SnapshotStep{}, snapshotAction{}, fmt.Errorf("key is one of Enter, Tab, Escape, ArrowUp, ArrowDown, ArrowLeft, ArrowRight or Space")
		}
		return workspace.SnapshotStep{Op: "key", Key: key}, snapshotAction{kind, key}, nil
	case "wait_ms":
		var ms int
		if json.Unmarshal(v, &ms) != nil || ms < 0 || ms > maxSnapshotWaitMS {
			return workspace.SnapshotStep{}, snapshotAction{}, fmt.Errorf("wait_ms is 0 to %d", maxSnapshotWaitMS)
		}
		return workspace.SnapshotStep{Op: "wait", MS: ms}, snapshotAction{kind, ""}, nil
	case "shot":
		var on bool
		if json.Unmarshal(v, &on) != nil || !on {
			return workspace.SnapshotStep{}, snapshotAction{}, fmt.Errorf("shot is true")
		}
		return workspace.SnapshotStep{Op: "shot"}, snapshotAction{kind, ""}, nil
	}
	return workspace.SnapshotStep{}, snapshotAction{}, fmt.Errorf("%q is not a step: one of tap, type, clear, select, key, wait_ms or shot", kind)
}

// snapshotTapValue is a tap that names what it taps by value (RFC HM §A5.5,
// §A5.6): {node, key, action} for an action of a list's item, {node,
// value} for a rating's star.
func snapshotTapValue(v json.RawMessage, t fluid.Tree, d fluid.Data) (workspace.SnapshotStep, snapshotAction, error) {
	var in struct {
		Node   string          `json:"node"`
		Key    string          `json:"key"`
		Action string          `json:"action"`
		Value  json.RawMessage `json:"value"`
	}
	const shape = "tap takes a node id, {node, key, action} for a list item's action or {node, value} for a rating's star"
	if err := strictJSON(v, &in); err != nil || in.Node == "" {
		return workspace.SnapshotStep{}, snapshotAction{}, errors.New(shape)
	}
	value := in.Value
	switch {
	case in.Key != "" && in.Action != "" && len(value) == 0:
		value, _ = json.Marshal(map[string]string{"key": in.Key, "action": in.Action})
	case in.Key == "" && in.Action == "" && len(value) > 0:
	default:
		return workspace.SnapshotStep{}, snapshotAction{}, errors.New(shape)
	}
	// A table's row is a select's, not a tap's.
	if n := fluid.FindNode(t, in.Node); n == nil || (n.Type != fluid.TypeList && n.Type != fluid.TypeRating) {
		return workspace.SnapshotStep{}, snapshotAction{}, fmt.Errorf("tap {node, ...} names a list or a rating; %q is not one (select picks a table's row)", in.Node)
	}
	return snapshotPartStep(t, d, in.Node, value, "tap")
}

// snapshotPartStep is the driver's tap on the part of node that value
// names: a table's row, a list item's action or a rating's star, found by
// the key the shell marks it with.
func snapshotPartStep(t fluid.Tree, d fluid.Data, node string, value json.RawMessage, kind string) (workspace.SnapshotStep, snapshotAction, error) {
	part, match, err := fluid.SnapshotRowPart(fluid.HeldRows(t, d, node), node, value)
	if err != nil {
		return workspace.SnapshotStep{}, snapshotAction{}, err
	}
	return workspace.SnapshotStep{Op: "tap_part", Node: node, Text: part, Match: match}, snapshotAction{kind, node}, nil
}

// choiceIndex is the place of value among the options of the choices node
// id in the tree.
func choiceIndex(t fluid.Tree, id string, value json.RawMessage) (int, error) {
	n := fluid.FindNode(t, id)
	if n == nil || n.Type != "choices" {
		return 0, fmt.Errorf("select names a choices node of the surface's tree; %q is not one", id)
	}
	var opts []struct {
		Value json.RawMessage `json:"value"`
	}
	if raw, ok := n.Props["options"]; !ok || json.Unmarshal(raw, &opts) != nil {
		return 0, fmt.Errorf("node %q has no options", id)
	}
	// compactJSON (history.go) sorts an object's keys, so an option
	// written in another order is still the same value.
	want := string(compactJSON(value))
	for i, o := range opts {
		if string(compactJSON(o.Value)) == want {
			return i, nil
		}
	}
	return 0, fmt.Errorf("node %q has no option of value %s", id, value)
}

func strictJSON(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

// snapshotActionsOut is how each step went, as the call named it. A step
// the driver never reached (one past a failed step) is absent.
func snapshotActionsOut(echo []snapshotAction, done []workspace.SnapshotStepResult) []map[string]any {
	out := []map[string]any{}
	for _, r := range done {
		if r.Step < 0 || r.Step >= len(echo) {
			continue
		}
		a := echo[r.Step]
		m := map[string]any{"step": r.Step, "ok": r.OK}
		if a.target != "" {
			m[a.kind] = a.target
		} else {
			m["action"] = a.kind
		}
		if !r.OK {
			m["reason"] = r.Reason
		}
		out = append(out, m)
	}
	return out
}

// snapshotEvents is what the steps would have sent: each event the page
// posted, checked as the core's intake checks it (fluid.EventMessage), and
// the person's bound input as the last state post carried it. Nothing of
// it was published.
func snapshotEvents(t fluid.Tree, d fluid.Data, posts []workspace.SnapshotPost) ([]map[string]any, map[string]any) {
	events := []map[string]any{}
	var state map[string]any
	for _, p := range posts {
		switch {
		case strings.HasSuffix(p.Path, "/_fluid/event"):
			var in struct {
				Node  string          `json:"node"`
				Name  string          `json:"name"`
				Value json.RawMessage `json:"value,omitempty"`
				TZ    string          `json:"tz,omitempty"`
				// SeenRev is the revision the page drew (RFC IH §6.7): every
				// event carries it. A snapshot draws the stored tree, so it
				// says nothing more here.
				SeenRev *int `json:"seen_rev,omitempty"`
			}
			if strictJSON(json.RawMessage(p.Body), &in) != nil {
				continue
			}
			ev := map[string]any{"step": p.Step, "node": in.Node, "name": in.Name}
			if len(in.Value) > 0 {
				ev["value"] = in.Value
			}
			if in.TZ != "" {
				ev["tz"] = in.TZ
			}
			if _, body, err := fluid.EventMessage(fluid.HeldRows(t, d, in.Node), in.Node, in.Name, in.Value, in.TZ); fluid.IsStale(err) {
				// What the intake answers 409 stale and the page drops
				// quietly: a node gone from the tree or a row gone from the
				// data (RFC HM D38), not a refusal of the event's form.
				ev["check"] = "stale: " + err.Error()
			} else if err != nil {
				ev["check"] = err.Error()
			} else {
				ev["check"] = "ok"
				var m fluid.Message
				if json.Unmarshal(body, &m) == nil {
					if m.Label != "" {
						ev["label"] = m.Label
					}
					if m.ValueLabel != "" {
						ev["value_label"] = m.ValueLabel
					}
				}
			}
			ev["then"] = "none"
			if fluid.HasReaction(t, in.Node, in.Name) {
				ev["then"] = "applied_locally"
			}
			events = append(events, ev)
		case strings.HasSuffix(p.Path, "/_fluid/state"):
			var in struct {
				Local map[string]json.RawMessage `json:"local"`
			}
			if json.Unmarshal([]byte(p.Body), &in) == nil && in.Local != nil {
				state = map[string]any{"step": p.Step, "local": in.Local}
			}
		}
	}
	return events, state
}
