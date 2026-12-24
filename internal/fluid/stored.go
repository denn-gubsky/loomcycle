package fluid

import (
	"bytes"
	"encoding/json"
)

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
}

// maxStoredPerID is how many nodes, and how many updates, of one id a write is
// compared with. A drawn node and the few its reactions put in its place are
// far under it; without it a tree of thousands costs their square.
const maxStoredPerID = 16

func storedOf(root *Node) stored {
	s := stored{nodes: map[string][]*Node{}, updates: map[string][]PatchOp{}, kinds: idKinds(Tree{Root: root})}
	walkPrepared(Tree{Root: root}, func(n *Node) {
		if len(s.nodes[n.ID]) < maxStoredPerID {
			s.nodes[n.ID] = append(s.nodes[n.ID], n)
		}
	}, func(op PatchOp) {
		if len(s.updates[op.ID]) < maxStoredPerID {
			s.updates[op.ID] = append(s.updates[op.ID], op)
		}
	})
	return s
}

// unchanged reports whether the tree held a node of n's id and type with the
// same value of prop.
func (s stored) unchanged(n *Node, prop string) bool {
	for _, o := range s.nodes[n.ID] {
		if o.Type == n.Type && sameProp(o.Props[prop], n.Props[prop]) {
			return true
		}
	}
	return false
}

// sets reports whether the tree held a prepared update of op's node that
// sets prop to the same value.
func (s stored) sets(op PatchOp, prop string) bool {
	for _, o := range s.updates[op.ID] {
		if sameProp(o.Props[prop], op.Props[prop]) {
			return true
		}
	}
	return false
}

// sameProp compares by meaning: a store may write the JSON back in another
// form. A prop set to null is one that is not there.
func sameProp(a, b json.RawMessage) bool {
	noA, noB := len(a) == 0 || isNull(a), len(b) == 0 || isNull(b)
	if noA || noB {
		return noA && noB
	}
	// sameJSON finds no number over its bounds equal, to itself either.
	return bytes.Equal(a, b) || sameJSON(a, b)
}
