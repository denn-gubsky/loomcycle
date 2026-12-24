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
	if err := checkNestedReactions(was, root); err != nil {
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
}

func storedOf(root *Node) stored {
	s := stored{nodes: map[string][]*Node{}, updates: map[string][]PatchOp{}, kinds: idKinds(Tree{Root: root})}
	walkPrepared(Tree{Root: root}, func(n *Node) {
		s.nodes[n.ID] = append(s.nodes[n.ID], n)
	}, func(op PatchOp) {
		s.updates[op.ID] = append(s.updates[op.ID], op)
	})
	return s
}

// unchanged reports whether the tree held a node of n's id and type with the
// same values of props.
func (s stored) unchanged(n *Node, props ...string) bool {
	for _, o := range s.nodes[n.ID] {
		if o.Type == n.Type && sameProps(o.Props, n.Props, props) {
			return true
		}
	}
	return false
}

// sets reports whether the tree held a prepared update of op's node that
// sets prop to the same value.
func (s stored) sets(op PatchOp, prop string) bool {
	for _, o := range s.updates[op.ID] {
		if sameProps(o.Props, op.Props, []string{prop}) {
			return true
		}
	}
	return false
}

// sameProps compares by meaning: a store may write the JSON back in another
// form.
func sameProps(a, b map[string]json.RawMessage, props []string) bool {
	for _, k := range props {
		x, y := a[k], b[k]
		if noX, noY := len(x) == 0 || isNull(x), len(y) == 0 || isNull(y); noX || noY {
			if noX != noY {
				return false
			}
			continue
		}
		if !sameJSON(x, y) {
			return false
		}
	}
	return true
}
