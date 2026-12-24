package fluid

import (
	"bytes"
	"encoding/json"
	"math"
)

// Tree is a surface's current UI and its revision. Rev counts the commands
// applied; the first render makes it 1.
type Tree struct {
	Rev  int   `json:"rev"`
	Root *Node `json:"root,omitempty"`
	// Transition is the hint of the command that made this revision. The
	// page follows the stored tree, not the commands, so the hint is kept
	// here for it to animate the revision as the agent asked. It is kept
	// normalised (NormalizeTransition); nil is morph. A prepared reaction's
	// revision (React) carries none: it is the next step of the screen the
	// person just acted on, and the page has already morphed to it ahead of
	// the runtime, so a fade or slide replayed when the stream catches up
	// would show the same change twice.
	Transition json.RawMessage `json:"transition,omitempty"`
	// NodeRev is the revision at which each node with an exclusive entry
	// last changed (RFC IH §6.7, nodeRevs): the core's, kept by Apply and
	// read by the intake; never sent to a page.
	NodeRev map[string]int `json:"node_rev,omitempty"`
}

// ParseTree reads a stored tree.
func ParseTree(raw []byte) (Tree, error) {
	var t Tree
	if err := json.Unmarshal(raw, &t); err != nil {
		return Tree{}, invalidf("stored tree: %v", err)
	}
	return t, nil
}

// Validate checks a tree the agent wrote whole: what CheckTree does, and the
// rules of the sources its nodes name.
func Validate(root *Node, lim Limits) error {
	if err := CheckTree(root, lim); err != nil {
		return err
	}
	return checkSources(nil, root)
}

// CheckTree checks what no single node can: ids unique across the tree, and
// the tree within the operator's node and byte bounds. It is for a tree that
// may hold nodes stored earlier (stored.go).
func CheckTree(root *Node, lim Limits) error {
	if root == nil {
		return invalidf("the tree is empty")
	}
	seen := map[string]bool{}
	count := 0
	var dup string
	walk(root, nil, func(n, _ *Node) bool {
		count++
		if seen[n.ID] {
			dup = n.ID
			return false
		}
		seen[n.ID] = true
		return true
	})
	if dup != "" {
		return invalidf("node id %q is used twice", dup)
	}
	if count > lim.nodes() {
		return invalidf("the tree has %d nodes, over %d", count, lim.nodes())
	}
	b, err := json.Marshal(root)
	if err != nil {
		return invalidf("the tree does not encode: %v", err)
	}
	if len(b) > lim.treeBytes() {
		return invalidf("the tree is %d bytes, over %d", len(b), lim.treeBytes())
	}
	if err := checkPanelsUnfiltered(root); err != nil {
		return err
	}
	if err := checkExclusiveSeesAll(root); err != nil {
		return err
	}
	if err := checkNestedReactions(root); err != nil {
		return err
	}
	// A patch puts nodes, and the reactions they carry, under a parent the
	// node was not parsed beneath, so its depth is known only here. A tree
	// stored deeper than ParseTree reads would stop the surface: its page,
	// its stream and the Surface tool all read the stored tree. So the tree
	// is held to what reads back.
	if _, err := ParseNode(b); err != nil {
		return err
	}
	return nil
}

// Command kinds the agent sends on the ui channel.
const (
	KindRender = "render"
	KindPatch  = "patch"
	KindClose  = "close"
)

// Patch operations.
const (
	PatchReplace = "replace"
	PatchUpdate  = "update"
	PatchInsert  = "insert"
	PatchRemove  = "remove"
)

// PatchOp is one operation of a patch.
type PatchOp struct {
	Op     string                     `json:"op"`
	ID     string                     `json:"id,omitempty"`
	Node   *Node                      `json:"node,omitempty"`
	Props  map[string]json.RawMessage `json:"props,omitempty"`
	Parent string                     `json:"parent,omitempty"`
	Index  *int                       `json:"index,omitempty"`
}

// Command is one message on the ui channel.
type Command struct {
	Fluid   int       `json:"fluid"`
	Kind    string    `json:"kind"`
	Tree    *Node     `json:"tree,omitempty"`
	Ops     []PatchOp `json:"ops,omitempty"`
	BaseRev *int      `json:"base_rev,omitempty"`
	// Rev is the revision the command makes. The Surface tool stamps it
	// before publishing, so the shell knows which tree it now shows.
	Rev int `json:"rev,omitempty"`
	// Transition is the agent's animation hint for this command; the shell
	// reads it, the core passes it through.
	Transition json.RawMessage `json:"transition,omitempty"`
}

// ParseCommand decodes a command and checks its shape. Applying it (Apply)
// checks it against the tree.
func ParseCommand(raw []byte) (Command, error) {
	if len(raw) > MaxCommandBytes {
		return Command{}, invalidf("a command is %d bytes, over %d", len(raw), MaxCommandBytes)
	}
	if err := strictKeys(raw); err != nil {
		return Command{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Command
	if err := dec.Decode(&c); err != nil {
		return Command{}, invalidf("command: %v", err)
	}
	if c.Fluid != Version {
		return Command{}, invalidf("fluid must be %d", Version)
	}
	switch c.Kind {
	case KindRender:
		if c.Tree == nil || len(c.Ops) > 0 {
			return Command{}, invalidf("render takes a tree and no ops")
		}
	case KindPatch:
		if c.Tree != nil || len(c.Ops) == 0 {
			return Command{}, invalidf("patch takes ops and no tree")
		}
		if len(c.Ops) > MaxPatchOps {
			return Command{}, invalidf("a patch has %d ops, over %d", len(c.Ops), MaxPatchOps)
		}
	case KindClose:
		if c.Tree != nil || len(c.Ops) > 0 {
			return Command{}, invalidf("close takes no tree and no ops")
		}
	default:
		return Command{}, invalidf("kind must be render, patch or close")
	}
	c.Transition = NormalizeTransition(c.Transition)
	return c, nil
}

// Transition kinds the page draws. A revision with no hint morphs.
const (
	TransitionMorph = "morph"
	TransitionFade  = "fade"
	TransitionSlide = "slide"
	TransitionNone  = "none"
)

// MaxTransitionMS is the longest a hint may ask a transition to take.
const MaxTransitionMS = 2000

// NormalizeTransition turns the agent's hint into the one the tree keeps
// and the page reads: a kind name, or {kind, ms} with ms a whole number of
// milliseconds in 0..MaxTransitionMS. It never refuses: the core took any
// hint before the page read one, so an agent that sends an odd hint keeps
// working. An unknown kind is morph, a key other than kind and ms is
// dropped, and an ms that is no number is dropped. A plain morph is no hint
// at all (nil), as is JSON null. The tree keeps the hint beside its root,
// outside Validate's byte budget, which is why only this small form is
// kept. Duplicate and case-colliding keys never reach here: ParseCommand's
// strictKeys refuses them anywhere in the command.
func NormalizeTransition(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	kind, ms := TransitionMorph, -1
	var name string
	if err := json.Unmarshal(trimmed, &name); err == nil {
		kind = transitionKind(name)
	} else {
		// Keys are read exactly: a struct would match "Kind" as well.
		var obj map[string]json.RawMessage
		if json.Unmarshal(trimmed, &obj) == nil {
			if v, ok := obj["kind"]; ok && json.Unmarshal(v, &name) == nil {
				kind = transitionKind(name)
			}
			var f float64
			if v, ok := obj["ms"]; ok && json.Unmarshal(v, &f) == nil {
				ms = int(math.Round(math.Min(math.Max(f, 0), MaxTransitionMS)))
			}
		}
	}
	if ms < 0 {
		if kind == TransitionMorph {
			return nil
		}
		b, _ := json.Marshal(kind)
		return b
	}
	b, _ := json.Marshal(struct {
		Kind string `json:"kind"`
		MS   int    `json:"ms"`
	}{kind, ms})
	return b
}

func transitionKind(name string) string {
	switch name {
	case TransitionFade, TransitionSlide, TransitionNone:
		return name
	}
	return TransitionMorph
}

// Apply returns the tree after the command, with its revision one higher.
// It never changes t. A patch whose base_rev is not the tree's revision is
// refused: it was written against a tree that has moved on.
//
// The effects the command writes must name nodes of the tree it makes.
func Apply(t Tree, c Command, lim Limits) (Tree, error) {
	next, err := apply(t, c, lim)
	if err != nil || next.Root == nil {
		return next, err
	}
	if err := checkMotions(t.Root, next.Root, c); err != nil {
		return Tree{}, err
	}
	if err := checkEffects(t.Root, next.Root, c); err != nil {
		return Tree{}, err
	}
	if err := checkLotties(t.Root, next.Root); err != nil {
		return Tree{}, err
	}
	if err := checkSounds(t.Root, next.Root); err != nil {
		return Tree{}, err
	}
	dropLostEffects(next.Root)
	return next, nil
}

// apply is Apply for a person's prepared reaction, which was checked as the
// agent wrote it.
func apply(t Tree, c Command, lim Limits) (Tree, error) {
	var root *Node
	switch c.Kind {
	case KindRender:
		root = c.Tree.clone()
		// A render releases every claim (RFC IH §6.7): what the agent sends
		// never carries one.
		dropClaims(root)
	case KindPatch:
		if t.Root == nil {
			return Tree{}, invalidf("there is no tree to patch: render first")
		}
		if c.BaseRev != nil && *c.BaseRev != t.Rev {
			return Tree{}, invalidf("base_rev %d is not the current revision %d", *c.BaseRev, t.Rev)
		}
		root = t.Root.clone()
		for i, op := range c.Ops {
			var err error
			if root, err = applyOp(root, op); err != nil {
				return Tree{}, invalidf("op %d: %v", i, err)
			}
		}
	case KindClose:
		return Tree{Rev: t.Rev + 1}, nil
	default:
		return Tree{}, invalidf("kind must be render, patch or close")
	}
	if err := CheckTree(root, lim); err != nil {
		return Tree{}, err
	}
	was := t.Root
	if c.Kind == KindRender {
		was = nil // the agent wrote every node of it
	}
	if err := checkSources(was, root); err != nil {
		return Tree{}, err
	}
	return Tree{Rev: t.Rev + 1, Root: root, Transition: c.Transition, NodeRev: nodeRevs(t, root, t.Rev+1)}, nil
}

func applyOp(root *Node, op PatchOp) (*Node, error) {
	switch op.Op {
	case PatchReplace:
		if op.Node == nil {
			return nil, invalidf("replace needs a node")
		}
		n, parent := find(root, op.ID)
		if n == nil {
			return nil, invalidf("no node %q", op.ID)
		}
		repl := op.Node.clone()
		dropClaims(repl)
		if parent == nil {
			return repl, nil
		}
		parent.Children[indexOf(parent, n)] = repl
	case PatchUpdate:
		n, _ := find(root, op.ID)
		if n == nil {
			return nil, invalidf("no node %q", op.ID)
		}
		if err := updateProps(n, op.Props); err != nil {
			return nil, err
		}
	case PatchInsert:
		if op.Node == nil {
			return nil, invalidf("insert needs a node")
		}
		parent, _ := find(root, op.Parent)
		if parent == nil {
			return nil, invalidf("no parent %q", op.Parent)
		}
		if spec, _ := specOf(parent.Type); !spec.container {
			return nil, invalidf("a %s has no children", parent.Type)
		}
		at := len(parent.Children)
		if op.Index != nil {
			if *op.Index < 0 || *op.Index > len(parent.Children) {
				return nil, invalidf("index %d is outside 0..%d", *op.Index, len(parent.Children))
			}
			at = *op.Index
		}
		ins := op.Node.clone()
		dropClaims(ins)
		kids := append([]*Node{}, parent.Children[:at]...)
		kids = append(kids, ins)
		parent.Children = append(kids, parent.Children[at:]...)
	case PatchRemove:
		n, parent := find(root, op.ID)
		if n == nil {
			return nil, invalidf("no node %q", op.ID)
		}
		if parent == nil {
			return nil, invalidf("the root cannot be removed: render a new tree")
		}
		i := indexOf(parent, n)
		parent.Children = append(parent.Children[:i:i], parent.Children[i+1:]...)
	default:
		return nil, invalidf("op must be replace, update, insert or remove")
	}
	return root, nil
}

// updateProps merges props into a node: a key set to null is removed. The
// id, the type and the children are not props; on, bind and from are, and
// the node is checked again as a whole afterwards.
func updateProps(n *Node, props map[string]json.RawMessage) error {
	if len(props) == 0 {
		return invalidf("update needs props")
	}
	fields := map[string]json.RawMessage{}
	for k, v := range n.Props {
		fields[k] = v
	}
	if len(n.On) > 0 {
		b, _ := json.Marshal(n.On)
		fields["on"] = b
	}
	if n.Bind != "" {
		b, _ := json.Marshal(n.Bind)
		fields["bind"] = b
	}
	if len(n.From) > 0 {
		b, _ := json.Marshal(n.From)
		fields["from"] = b
	}
	// An update changes the node, which releases its claim (RFC IH §6.7);
	// and the claim's props are the core's, never the update's to set.
	delete(fields, PropClaimedBy)
	delete(fields, PropClaimedAt)
	for k, v := range props {
		switch k {
		case "id", "type", "children":
			return invalidf("update cannot change %s: replace the node", k)
		case PropClaimedBy, PropClaimedAt:
			continue
		}
		if isNull(v) {
			delete(fields, k)
		} else {
			fields[k] = v
		}
	}
	detachText(n, fields, props)
	fields["id"], _ = json.Marshal(n.ID)
	fields["type"], _ = json.Marshal(n.Type)
	// The children are read with the node: a check may hold a prop to
	// them (a tabs' selected to its panels, RFC HM §A5.4).
	if len(n.Children) > 0 {
		fields["children"], _ = json.Marshal(n.Children)
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return invalidf("props do not encode: %v", err)
	}
	updated, err := ParseNode(raw)
	if err != nil {
		return err
	}
	updated.Children = n.Children
	*n = *updated
	return nil
}

func indexOf(parent, n *Node) int {
	for i, k := range parent.Children {
		if k == n {
			return i
		}
	}
	return -1
}
