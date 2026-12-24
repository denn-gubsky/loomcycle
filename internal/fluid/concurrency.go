package fluid

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// Concurrent gestures on a shared surface (RFC IH §6.7, D9). Every event the
// page posts carries seen_rev, the revision it drew. Two opt-in flags on an
// on entry make the core hold a gesture to the stored tree:
//
//   - exclusive: accepted only when the node has not changed since the
//     revision the person saw (its node_rev <= seen_rev), else 409 stale.
//   - claim: the first accepted event on the node claims it, by
//     compare-and-set on the stored tree (the node gains claimed_by and
//     claimed_at); a later one is 409 claimed until the agent changes or
//     re-renders the node.
//
// node_rev is the revision at which a node last changed, kept on the stored
// tree for every node with an exclusive entry: its own fields and its
// subtree, a claim's two props aside. A claim moves the tree's revision (the
// page must show it) but no node's node_rev.

// The props the core writes on a claimed node. They are the core's alone: a
// command or a prepared reaction that sets them has them dropped, and one
// that changes the node or re-renders the tree releases the claim.
const (
	PropClaimedBy = "claimed_by"
	PropClaimedAt = "claimed_at"
)

// ErrClaimed is a claim gesture on a node someone has claimed, the claimer
// included: a claimed node takes no claim until the agent changes it.
var ErrClaimed = fmt.Errorf("%w: the node is claimed", ErrInvalid)

// Guards are the flags of a node's on entry for an event.
type Guards struct {
	Exclusive, Claim bool
}

// EventGuards is node's guards for the event name in t; zero when the node
// or the event is not there.
func EventGuards(t Tree, node, name string) Guards {
	if t.Root == nil {
		return Guards{}
	}
	n, _ := find(t.Root, node)
	if n == nil {
		return Guards{}
	}
	h, ok := handlerFor(n, name)
	if !ok {
		return Guards{}
	}
	return Guards{Exclusive: h.Exclusive, Claim: h.Claim}
}

// HasThen reports whether node's on entry for the event name carries a then
// of its own (HasReaction also counts a dialog's dismiss, which the core
// closes).
func HasThen(t Tree, node, name string) bool {
	if t.Root == nil {
		return false
	}
	n, _ := find(t.Root, node)
	if n == nil {
		return false
	}
	h, ok := handlerFor(n, name)
	return ok && len(h.Then) > 0
}

// ClaimedBy is who claimed node in t, "" when no one has (or no such node).
func ClaimedBy(t Tree, node string) string {
	if t.Root == nil {
		return ""
	}
	n, _ := find(t.Root, node)
	if n == nil {
		return ""
	}
	var by string
	_ = json.Unmarshal(n.Props[PropClaimedBy], &by)
	return by
}

// NodeChangedSince reports whether node changed after revision seen: its
// node_rev is above it. A node with no node_rev kept (no exclusive entry
// when the tree was stored) counts as changed at the tree's revision.
func NodeChangedSince(t Tree, node string, seen int) bool {
	r, ok := t.NodeRev[node]
	if !ok {
		r = t.Rev
	}
	return r > seen
}

// Claim is t with node claimed by subject at the time at: the two props set
// on it, the tree one revision up with no transition (the page morphs to
// it), node_rev unchanged. It refuses a node t lacks (ErrNoNode) or one
// already claimed (ErrClaimed), and a claimed tree over the bounds.
func Claim(t Tree, node, subject string, at time.Time, lim Limits) (Tree, error) {
	if t.Root == nil {
		return t, fmt.Errorf("%w: %q", ErrNoNode, node)
	}
	root := t.Root.clone()
	n, _ := find(root, node)
	if n == nil {
		return t, fmt.Errorf("%w: %q", ErrNoNode, node)
	}
	if _, ok := n.Props[PropClaimedBy]; ok {
		return t, ErrClaimed
	}
	n.Props[PropClaimedBy], _ = json.Marshal(subject)
	// Nanoseconds, not seconds: claimed_at is what tells one claim from the
	// same person's next, and a release must not free a claim made again
	// within the same second.
	n.Props[PropClaimedAt], _ = json.Marshal(at.UTC().Format(time.RFC3339Nano))
	if err := CheckTree(root, lim); err != nil {
		return t, err
	}
	return Tree{Rev: t.Rev + 1, Root: root, NodeRev: t.NodeRev}, nil
}

// Unclaim is t with subject's claim of node taken back, one revision up
// (never back to the revision before the claim, which a page may have drawn
// with the claim): what the intake does when the claimed event could not be
// published. It refuses a node t lacks or one subject does not hold.
func Unclaim(t Tree, node, subject string) (Tree, error) {
	if ClaimedBy(t, node) != subject || subject == "" {
		return t, fmt.Errorf("%w: %q is not claimed by the subject", ErrInvalid, node)
	}
	root := t.Root.clone()
	n, _ := find(root, node)
	delete(n.Props, PropClaimedBy)
	delete(n.Props, PropClaimedAt)
	return Tree{Rev: t.Rev + 1, Root: root, NodeRev: t.NodeRev}, nil
}

// dropClaims takes the core's claim props off every node of n's subtree:
// what a command or a reaction brings in never carries a claim.
func dropClaims(n *Node) {
	walk(n, nil, func(c, _ *Node) bool {
		delete(c.Props, PropClaimedBy)
		delete(c.Props, PropClaimedAt)
		return true
	})
}

// nodeRevs is the node_rev of every node of root with an exclusive entry, as
// the tree at revision rev that replaces old: a node equal to old's node of
// the same id (its subtree, claims aside) keeps old's node_rev; any other
// is rev.
func nodeRevs(old Tree, root *Node, rev int) map[string]int {
	var out map[string]int
	walk(root, nil, func(n, _ *Node) bool {
		if !hasExclusive(n) {
			return true
		}
		if out == nil {
			out = map[string]int{}
		}
		out[n.ID] = rev
		if prev, ok := old.NodeRev[n.ID]; ok && old.Root != nil {
			if o, _ := find(old.Root, n.ID); o != nil && sameContent(o, n) {
				out[n.ID] = prev
			}
		}
		return true
	})
	return out
}

func hasExclusive(n *Node) bool {
	for _, h := range n.On {
		if h.Exclusive {
			return true
		}
	}
	return false
}

// sameContent reports whether two subtrees are equal, the claim props aside.
func sameContent(a, b *Node) bool {
	ca, cb := a.clone(), b.clone()
	dropClaims(ca)
	dropClaims(cb)
	ja, errA := json.Marshal(ca)
	jb, errB := json.Marshal(cb)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}
