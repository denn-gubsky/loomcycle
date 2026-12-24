package fluid

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Who sees a node (RFC IH §6.4, D8). A shared surface keeps one tree, and a
// node may carry visible_to: a list of the people it is shown to. The core
// takes every node not visible to a person, with its subtree, out of what it
// serves that person and out of the tree it checks that person's events
// against, so a hidden node never reaches their page and they cannot act on
// it. The data model is not filtered (D8): a value bound by a hidden node is
// still in the model every page holds.

// PropVisibleTo is the node prop naming who sees the node.
const PropVisibleTo = "visible_to"

// The entries visible_to takes beside user:<id> and group:<id>.
const (
	VisibleOwner        = "owner"
	VisibleParticipants = "participants"
	VisibleViewers      = "viewers"
)

// The roles a Viewer holds: the surface's owner, a participant or a viewer
// (store.WorkspaceRole*).
const (
	RoleOwner       = "owner"
	RoleParticipant = "participant"
	RoleViewer      = "viewer"
)

// Bounds of a visible_to list and of the ids it names.
const (
	MaxVisibleTo   = 32
	maxVisibleName = 128
)

// Viewer is the person a tree is filtered for: their subject, their role on
// the surface and the groups they are in (closed over nesting). Groups are
// read only when the tree names a group (NamesGroups).
type Viewer struct {
	Subject string
	Role    string
	Groups  []string
}

// visibleTo is n's visible_to list; nil when it has none.
func visibleTo(n *Node) []string {
	raw, ok := n.Props[PropVisibleTo]
	if !ok {
		return nil
	}
	var list []string
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	return list
}

// checkVisibleTo holds a node's visible_to to 1 to MaxVisibleTo entries,
// each owner, participants, viewers, user:<id> or group:<id>, none twice.
func checkVisibleTo(n *Node) error {
	raw, ok := n.Props[PropVisibleTo]
	if !ok {
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil || len(list) == 0 || len(list) > MaxVisibleTo {
		return invalidf("node %q: visible_to is a list of 1 to %d entries: owner, participants, viewers, user:<id> or group:<id>", n.ID, MaxVisibleTo)
	}
	seen := map[string]bool{}
	for _, e := range list {
		if !validVisibleEntry(e) {
			return invalidf("node %q: visible_to entry %q: owner, participants, viewers, user:<id> or group:<id>", n.ID, e)
		}
		if seen[e] {
			return invalidf("node %q: visible_to names %q twice", n.ID, e)
		}
		seen[e] = true
	}
	return nil
}

// CheckAudience holds list to what a visible_to may name.
func CheckAudience(list []string) error {
	if list != nil && len(list) == 0 {
		return invalidf("to names nobody; leave it out for everyone")
	}
	if len(list) > MaxVisibleTo {
		return invalidf("to names at most %d", MaxVisibleTo)
	}
	for _, e := range list {
		if !validVisibleEntry(e) {
			return invalidf("to entry %q: owner, participants, viewers, user:<id> or group:<id>", e)
		}
	}
	return nil
}

func validVisibleEntry(e string) bool {
	switch e {
	case VisibleOwner, VisibleParticipants, VisibleViewers:
		return true
	}
	kind, id, ok := strings.Cut(e, ":")
	if !ok || (kind != "user" && kind != "group") {
		return false
	}
	return id != "" && utf8.ValidString(id) && utf8.RuneCountInString(id) <= maxVisibleName &&
		!strings.ContainsFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || r == '*' || r == '?' })
}

// sees reports whether v is among the people n's own visible_to names.
func (v Viewer) sees(n *Node) bool {
	list := visibleTo(n)
	return list == nil || v.Among(list)
}

// Among reports whether v is one of the people list names, as a visible_to
// names them.
func (v Viewer) Among(list []string) bool {
	for _, e := range list {
		switch {
		case e == VisibleOwner:
			if v.Role == RoleOwner {
				return true
			}
		case e == VisibleParticipants:
			if v.Role == RoleParticipant {
				return true
			}
		case e == VisibleViewers:
			if v.Role == RoleViewer {
				return true
			}
		case strings.HasPrefix(e, "user:"):
			if v.Subject != "" && e[len("user:"):] == v.Subject {
				return true
			}
		case strings.HasPrefix(e, "group:"):
			if slices.Contains(v.Groups, e[len("group:"):]) {
				return true
			}
		}
	}
	return false
}

// HasVisibleTo reports whether any node of t carries visible_to.
func HasVisibleTo(t Tree) bool {
	found := false
	if t.Root != nil {
		walk(t.Root, nil, func(n, _ *Node) bool {
			_, found = n.Props[PropVisibleTo]
			return !found
		})
	}
	return found
}

// NamesGroups reports whether a visible_to of t names a group: only then is
// a person's group membership needed to filter it.
func NamesGroups(t Tree) bool {
	found := false
	if t.Root != nil {
		walk(t.Root, nil, func(n, _ *Node) bool {
			for _, e := range visibleTo(n) {
				if strings.HasPrefix(e, "group:") {
					found = true
				}
			}
			return !found
		})
	}
	return found
}

// VisibleTree is t as v sees it: every node whose visible_to does not name
// v taken out with its subtree, the root included (the tree is then empty).
// A then of a node v sees that names a node taken out, or carries a
// visible_to, is dropped from the copy v gets, so the page's own copy of a
// prepared reaction cannot show v a hidden node's id or text ahead of the
// stream; the core still applies it to the stored tree. A tree with no
// visible_to is returned as it is. t is never changed.
func VisibleTree(t Tree, v Viewer) Tree {
	if t.Root == nil || !HasVisibleTo(t) {
		return t
	}
	out := Tree{Rev: t.Rev, Transition: t.Transition}
	if !v.sees(t.Root) {
		return out
	}
	hidden := map[string]bool{}
	hiddenUnder(t.Root, v, false, hidden)
	out.Root = prune(t.Root, v, hidden)
	// node_rev is keyed by node id: the view keeps only the ids it shows,
	// so not even the core's own bookkeeping names a hidden node.
	for id, r := range t.NodeRev {
		if hidden[id] {
			continue
		}
		if out.NodeRev == nil {
			out.NodeRev = map[string]int{}
		}
		out.NodeRev[id] = r
	}
	return out
}

// hiddenUnder records the ids of n's subtree v does not see: a node hidden
// itself or under a hidden one. (walk stops altogether when its callback
// says false, so it cannot skip one subtree and go on.)
func hiddenUnder(n *Node, v Viewer, under bool, hidden map[string]bool) {
	under = under || !v.sees(n)
	if under {
		hidden[n.ID] = true
	}
	for _, k := range n.Children {
		hiddenUnder(k, v, under, hidden)
	}
}

// prune copies n without the children v does not see, and without a then
// that could show v what it does not see.
func prune(n *Node, v Viewer, hidden map[string]bool) *Node {
	c := &Node{ID: n.ID, Type: n.Type, Bind: n.Bind, From: n.From, Props: n.Props}
	if len(n.On) > 0 {
		c.On = make(map[string]Handler, len(n.On))
		for g, h := range n.On {
			if len(h.Then) > 0 && thenLeaks(h.Then, hidden) {
				h.Then = nil
			}
			c.On[g] = h
		}
	}
	keepEffects(c, func(e Effect) bool { return !hidden[e.Target()] })
	for _, k := range n.Children {
		if v.sees(k) {
			c.Children = append(c.Children, prune(k, v, hidden))
		}
	}
	return c
}

// thenLeaks reports whether a then names a hidden node's id anywhere in its
// text, or carries a visible_to: read as text, so an id inside a nested on
// or a node's prop counts too. A label that happens to equal a hidden id
// costs the page its reaction ahead of the stream, and is also a small
// leak: the then drops out of the person's view when a node of that id is
// hidden from them, so their view changes (and their stream sends it)
// though nothing they can see did. It tells them that some hidden node's id
// equals a string in a then they hold, never what the node holds.
func thenLeaks(then []PatchOp, hidden map[string]bool) bool {
	b, err := json.Marshal(then)
	if err != nil {
		return true
	}
	text := string(b)
	if strings.Contains(text, `"`+PropVisibleTo+`"`) {
		return true
	}
	// Each id is looked up as json.Marshal writes it, quotes and escapes
	// included: a raw `"`+id+`"` misses an id the encoder escapes (`"`, `\`,
	// `<` …), and a then naming that hidden node would pass as clean.
	for id := range hidden {
		q, err := json.Marshal(id)
		if err != nil || strings.Contains(text, string(q)) {
			return true
		}
	}
	return false
}

// OnePerson is who alone sees node in t, when some visible_to on the way
// from the root to it names one person only: "owner" or "user:<id>" (the
// caller knows whether the owner is that user). ok is false when several
// people may see it, or the node is not in t.
func OnePerson(t Tree, node string) (who []string, ok bool) {
	if t.Root == nil {
		return nil, false
	}
	var path []*Node
	var dfs func(n *Node) bool
	dfs = func(n *Node) bool {
		path = append(path, n)
		if n.ID == node {
			return true
		}
		for _, k := range n.Children {
			if dfs(k) {
				return true
			}
		}
		path = path[:len(path)-1]
		return false
	}
	if !dfs(t.Root) {
		return nil, false
	}
	for _, n := range path {
		list := visibleTo(n)
		if len(list) == 0 {
			continue
		}
		single := true
		for _, e := range list {
			if e != VisibleOwner && !strings.HasPrefix(e, "user:") {
				single = false
			}
		}
		if single {
			return list, true
		}
	}
	return nil, false
}

// checkExclusiveSeesAll refuses an exclusive entry on a node with a
// descendant that carries visible_to. An exclusive gesture is refused when
// the node or anything under it changed (node_rev), so over a subtree that
// hides part of itself from some people it would tell them, by a 409, that a
// part they cannot see moved. Put the exclusive gesture beside the hidden
// part, not above it.
func checkExclusiveSeesAll(root *Node) error {
	var err error
	walk(root, nil, func(n, _ *Node) bool {
		if !hasExclusive(n) {
			return true
		}
		for _, c := range n.Children {
			walk(c, nil, func(d, _ *Node) bool {
				if _, ok := d.Props[PropVisibleTo]; ok {
					err = invalidf("node %q: an exclusive gesture's node holds no visible_to below it (node %q): a change to what some cannot see would refuse their gesture", n.ID, d.ID)
					return false
				}
				return true
			})
			if err != nil {
				return false
			}
		}
		return true
	})
	return err
}

// checkPanelsUnfiltered refuses visible_to on a tabs' panel: a person's tabs
// would then count other panels than the agent's, and the index an event
// sends, or selected, would name another panel. Put visible_to inside the
// panel instead.
func checkPanelsUnfiltered(root *Node) error {
	var err error
	walk(root, nil, func(n, _ *Node) bool {
		if n.Type != TypeTabs {
			return true
		}
		for _, c := range n.Children {
			if _, ok := c.Props[PropVisibleTo]; ok {
				err = invalidf("node %q: a tabs' panel takes no visible_to: put it on the panel's content", c.ID)
				return false
			}
		}
		return true
	})
	return err
}
