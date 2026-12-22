package fluid

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Prepared reactions (RFC HM §4, Amendment 3). A node's on entry may carry
// then: a patch the core applies to the stored tree when the person
// triggers the event, before it publishes the event, so the agent can
// prepare the next screen for each answer in one call and the person sees it
// at once. A then is checked when the agent sends the tree, as far as a
// patch can be checked without the tree it will meet: each op's shape, the
// nodes it carries against the catalog, their ids. Whether it still applies
// (the ids it names are there, the ids it inserts are free) is known only
// when it is applied; one that no longer does is skipped.

// parseHandlers reads a node's on: each gesture to {event, wake?, then?},
// no other key. A then's nodes are parsed one level below the node, so a
// chain of reactions nests no deeper than a tree may.
func parseHandlers(raw json.RawMessage, id string, depth int) (map[string]Handler, error) {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return nil, invalidf("node %q: on must map a gesture to {event, wake, then}", id)
	}
	out := make(map[string]Handler, len(entries))
	for _, g := range sortedKeys(entries) {
		var h struct {
			Event     string            `json:"event"`
			Wake      bool              `json:"wake"`
			Then      []json.RawMessage `json:"then"`
			Exclusive bool              `json:"exclusive"`
			Claim     bool              `json:"claim"`
			Effects   json.RawMessage   `json:"effects"`
			Share     bool              `json:"share"`
		}
		dec := json.NewDecoder(bytes.NewReader(entries[g]))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&h); err != nil {
			return nil, invalidf("node %q: on %q must be {event, wake?, then?, exclusive?, claim?, effects?, share?}: %v", id, g, err)
		}
		if !namePattern.MatchString(h.Event) {
			return nil, invalidf("node %q: event name %q: a-z, 0-9 and _, starting with a letter, at most 32", id, h.Event)
		}
		handler := Handler{Event: h.Event, Wake: h.Wake, Exclusive: h.Exclusive, Claim: h.Claim, Share: h.Share}
		if len(h.Effects) > 0 && !isNull(h.Effects) {
			var err error
			if handler.Effects, err = parseEffects(h.Effects); err != nil {
				return nil, invalidf("node %q: on %q: %v", id, g, err)
			}
		}
		if h.Share && len(handler.Effects) == 0 {
			return nil, invalidf("node %q: on %q: share is for effects, and there are none", id, g)
		}
		if h.Then != nil {
			if len(h.Then) == 0 || len(h.Then) > MaxPatchOps {
				return nil, invalidf("node %q: on %q: then is 1 to %d patch ops", id, g, MaxPatchOps)
			}
			for i, opRaw := range h.Then {
				op, err := parseThenOp(opRaw, depth+1)
				if err != nil {
					return nil, invalidf("node %q: on %q: then op %d: %v", id, g, i, err)
				}
				handler.Then = append(handler.Then, op)
			}
		}
		out[g] = handler
	}
	return out, nil
}

// parseThenOp reads one op of a then and checks what can be checked of it
// before it meets a tree.
func parseThenOp(raw json.RawMessage, depth int) (PatchOp, error) {
	var o struct {
		Op     string                     `json:"op"`
		ID     string                     `json:"id"`
		Node   json.RawMessage            `json:"node"`
		Props  map[string]json.RawMessage `json:"props"`
		Parent string                     `json:"parent"`
		Index  *int                       `json:"index"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil {
		return PatchOp{}, fmt.Errorf("must be {op, id?, node?, props?, parent?, index?}: %v", err)
	}
	op := PatchOp{Op: o.Op, ID: o.ID, Props: o.Props, Parent: o.Parent, Index: o.Index}
	if len(o.Node) > 0 && !isNull(o.Node) {
		n, err := parseNode(o.Node, depth)
		if err != nil {
			return PatchOp{}, err
		}
		if dup := duplicateID(n); dup != "" {
			return PatchOp{}, fmt.Errorf("node id %q is used twice in its node", dup)
		}
		op.Node = n
	}
	return op, checkThenOp(op, depth)
}

// checkThenOp checks an op's shape: the fields its kind takes and no other,
// well-formed ids, and an update's props as a node would read them.
func checkThenOp(op PatchOp, depth int) error {
	has := map[string]bool{"id": op.ID != "", "node": op.Node != nil, "props": op.Props != nil, "parent": op.Parent != "", "index": op.Index != nil}
	var takes []string
	switch op.Op {
	case PatchReplace:
		takes = []string{"id", "node"}
	case PatchUpdate:
		takes = []string{"id", "props"}
	case PatchInsert:
		takes = []string{"parent", "node", "index"}
	case PatchRemove:
		takes = []string{"id"}
	default:
		return fmt.Errorf("op must be replace, update, insert or remove")
	}
	allowed := map[string]bool{}
	for _, k := range takes {
		allowed[k] = true
	}
	for _, k := range sortedKeys(has) {
		if has[k] && !allowed[k] {
			return fmt.Errorf("%s takes no %s", op.Op, k)
		}
	}
	switch op.Op {
	case PatchReplace:
		if op.Node == nil {
			return fmt.Errorf("replace needs a node")
		}
	case PatchUpdate:
		if len(op.Props) == 0 {
			return fmt.Errorf("update needs props")
		}
		for _, k := range sortedKeys(op.Props) {
			switch k {
			case "id", "type", "children":
				return fmt.Errorf("update cannot change %s: replace the node", k)
			}
		}
		if raw, ok := op.Props["on"]; ok && !isNull(raw) {
			if _, err := parseHandlers(raw, op.ID, depth); err != nil {
				return err
			}
		}
		if raw, ok := op.Props["bind"]; ok && !isNull(raw) {
			var b string
			if json.Unmarshal(raw, &b) != nil || !bindPattern.MatchString(b) {
				return fmt.Errorf("bind key: a letter or _, then letters, digits and _, at most 64")
			}
		}
		// Which props bind depends on the node's type, known only when the
		// reaction applies (updateProps checks the node again); the shape is
		// checked here.
		if raw, ok := op.Props["from"]; ok && !isNull(raw) {
			if _, err := parseFrom(raw, op.ID); err != nil {
				return err
			}
		}
	case PatchInsert:
		if op.Node == nil {
			return fmt.Errorf("insert needs a node")
		}
		if !idPattern.MatchString(op.Parent) {
			return fmt.Errorf("parent %q: 1-64 of A-Z a-z 0-9 _ -", op.Parent)
		}
		if op.Index != nil && *op.Index < 0 {
			return fmt.Errorf("index is not negative")
		}
		return nil
	}
	if !idPattern.MatchString(op.ID) {
		return fmt.Errorf("id %q: 1-64 of A-Z a-z 0-9 _ -", op.ID)
	}
	return nil
}

// duplicateID is an id used twice within one subtree, or "".
func duplicateID(root *Node) string {
	seen := map[string]bool{}
	dup := ""
	walk(root, nil, func(n, _ *Node) bool {
		if seen[n.ID] {
			dup = n.ID
			return false
		}
		seen[n.ID] = true
		return true
	})
	return dup
}

// handlerFor is node n's on entry for the event name: the first by gesture,
// so the channel an event goes on and the reaction it triggers are read
// from the same entry.
func handlerFor(n *Node, name string) (Handler, bool) {
	if h, ok := themeSwitchHandler(n, name); ok {
		return h, true
	}
	for _, g := range sortedKeys(n.On) {
		if h := n.On[g]; h.Event == name {
			return h, true
		}
	}
	return Handler{}, false
}

// HasReaction reports whether node's on entry for the event name carries a
// then: a cheap look the intake takes before the link's gates, leaving the
// patch itself (React) to after them.
func HasReaction(t Tree, node, name string) bool {
	if t.Root == nil {
		return false
	}
	n, _ := find(t.Root, node)
	if n == nil {
		return false
	}
	h, ok := handlerFor(n, name)
	// A dialog's dismiss always reacts: the core closes the dialog in the
	// stored tree when its then does not (D30).
	return ok && (len(h.Then) > 0 || n.Type == TypeDialog)
}

// React applies the prepared reaction of node's event name to t: the tree
// after it, its revision one higher, and true. A node whose entry carries
// no then answers t and false with no error. A then that no longer applies
// (the agent changed the tree since, an id it names is gone or one it
// inserts is taken) answers t, false and why: the event is still the
// person's and is published; only the reaction is skipped. A dialog's
// dismiss reacts with its then and, where the then leaves the dialog open,
// the core's own close (D30); a then that no longer applies is dropped and
// the close still made.
//
// An effect whose target the then takes away is left in the tree: the page
// plays nothing for it (effect.go).
func React(t Tree, node, name string, lim Limits) (Tree, bool, error) {
	return ReactAs(t, node, name, lim, true)
}

// ReactAs is React with the core's own close of a dismissed dialog (D30)
// made only when closeDialog: a dialog several people of a shared surface
// see is closed on the page of the person who closed it, never in the tree
// everyone shares (RFC IH D7). Its then, if any, still applies.
func ReactAs(t Tree, node, name string, lim Limits, closeDialog bool) (Tree, bool, error) {
	if t.Root == nil {
		return t, false, invalidf("the surface shows no tree")
	}
	n, _ := find(t.Root, node)
	if n == nil {
		return t, false, fmt.Errorf("%w: %q", ErrNoNode, node)
	}
	h, ok := handlerFor(n, name)
	if !ok {
		return t, false, invalidf("node %q declares no event %q", node, name)
	}
	ops := h.Then
	if n.Type == TypeDialog && closeDialog {
		ops = closeDismissedDialog(t, node, ops, lim)
	}
	if len(ops) == 0 {
		return t, false, nil
	}
	next, err := apply(t, Command{Fluid: Version, Kind: KindPatch, Ops: ops}, lim)
	if err != nil {
		return t, false, err
	}
	return next, true, nil
}
