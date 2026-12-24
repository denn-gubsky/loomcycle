package fluid

import "encoding/json"

// A surface outlives the release that stored its tree. A prop a rule now
// reads was free before the rule, and the page ignored it, so a stored tree
// may hold a value the rule refuses. Reading the tree never checks such a
// rule, and a write checks it only on what the write changes: else one old
// node would refuse every later patch, and a person's prepared reaction or
// claim with it.

// checkWritten holds what a write changes to the rules added after trees were
// stored without them (RFC IR). was is the tree before, nil when the agent
// wrote every node.
//
// What storedOf records counts as checked at the next write, so each rule
// must look everywhere storedOf does: at every node walkPrepared visits.
func checkWritten(was, root *Node) error {
	// The one rule that does not spare what was stored: it bounds the cost of
	// the walks below, and of every other over the tree's reactions.
	if err := checkNestedReactions(root); err != nil {
		return err
	}
	old := storedOf(was)
	if err := checkImages(root, old); err != nil {
		return err
	}
	if err := checkTexts(root, old); err != nil {
		return err
	}
	return checkRowSources(root, old)
}

// stored is what a tree held before a write, by id: its nodes, those its
// prepared reactions would put included, and the updates those would make.
type stored struct {
	nodes   map[string][]*Node
	updates map[string][]PatchOp
	kinds   map[string]idKind
	// values are what one prop held, read when a rule first asks: a tree may
	// prepare thousands of nodes of one id, and comparing each with all of
	// them would cost their square.
	values map[storedProp]*heldValues
}

// heldValues are a prop's values as they were written, and by meaning. The
// second is read only for a value the first does not hold: a short number
// like 1e400 has a long meaning.
type heldValues struct {
	raw      map[string]bool
	meanings map[string]bool
}

func (h *heldValues) has(v json.RawMessage) bool {
	if h.raw[string(v)] {
		return true
	}
	if h.meanings == nil {
		h.meanings = map[string]bool{}
		for old := range h.raw {
			h.meanings[meaning(json.RawMessage(old))] = true
		}
	}
	return h.meanings[meaning(v)]
}

// storedProp names a prop of the nodes of one id and type, or of the updates
// of one id.
type storedProp struct {
	id, typ, prop string
	update        bool
}

func storedOf(root *Node) stored {
	s := stored{nodes: map[string][]*Node{}, updates: map[string][]PatchOp{}, kinds: idKinds(Tree{Root: root}), values: map[storedProp]*heldValues{}}
	walkPrepared(Tree{Root: root}, func(n *Node) {
		s.nodes[n.ID] = append(s.nodes[n.ID], n)
	}, func(op PatchOp) {
		s.updates[op.ID] = append(s.updates[op.ID], op)
	})
	return s
}

// unchanged reports whether the tree held a node of n's id and type with the
// same value of prop.
func (s stored) unchanged(n *Node, prop string) bool {
	k := storedProp{id: n.ID, typ: n.Type, prop: prop}
	had, ok := s.values[k]
	if !ok {
		had = &heldValues{raw: map[string]bool{}}
		for _, o := range s.nodes[n.ID] {
			if o.Type == n.Type {
				had.raw[string(o.Props[prop])] = true
			}
		}
		s.values[k] = had
	}
	return had.has(n.Props[prop])
}

// sets reports whether the tree held a prepared update of op's node that
// sets prop to the same value.
func (s stored) sets(op PatchOp, prop string) bool {
	k := storedProp{id: op.ID, prop: prop, update: true}
	had, ok := s.values[k]
	if !ok {
		had = &heldValues{raw: map[string]bool{}}
		for _, o := range s.updates[op.ID] {
			had.raw[string(o.Props[prop])] = true
		}
		s.values[k] = had
	}
	return had.has(op.Props[prop])
}

// meaning is one text for every way to write a JSON value, since a store may
// write it back in another form: two values have the same meaning when
// sameJSON says so, and a number it will not read exactly has that of its
// digits. A prop set to null is one that is not there: "".
func meaning(raw json.RawMessage) string {
	if len(raw) == 0 || isNull(raw) {
		return ""
	}
	v, ok := decodeNumbers(raw)
	if !ok {
		return "?" + string(raw)
	}
	// Strings and numbers get a letter each, so "1" is not 1.
	var mark func(v any) any
	mark = func(v any) any {
		switch x := v.(type) {
		case json.Number:
			if r, ok := exactNumber(x); ok {
				return "n" + r.RatString()
			}
			return "n" + string(x)
		case string:
			return "s" + x
		case []any:
			for i := range x {
				x[i] = mark(x[i])
			}
		case map[string]any:
			for k := range x {
				x[k] = mark(x[k])
			}
		}
		return v
	}
	b, err := json.Marshal(mark(v))
	if err != nil {
		return "?" + string(raw)
	}
	return string(b)
}
