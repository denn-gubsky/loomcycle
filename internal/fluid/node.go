package fluid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
)

// Version is the protocol version every message carries as "fluid".
const Version = 1

// Bounds of a tree. The node and byte limits are operator settings
// (workspace.surface); these are their defaults and ceilings.
const (
	MaxDepth            = 32
	DefaultMaxNodes     = 2000
	MaxMaxNodes         = 10000
	DefaultMaxTreeBytes = 256 << 10
	MaxMaxTreeBytes     = 1 << 20
	// MaxCommandBytes is one command: one channel message (RFC HL max_bytes).
	MaxCommandBytes = 64 << 10
	// MaxPatchOps bounds one patch.
	MaxPatchOps = 500
)

// Limits are the operator's bounds on a surface's tree. A zero field takes
// its default.
type Limits struct {
	MaxNodes     int
	MaxTreeBytes int
}

func (l Limits) nodes() int {
	if l.MaxNodes > 0 {
		return l.MaxNodes
	}
	return DefaultMaxNodes
}

// TreeBytes is the most bytes a tree may take as JSON.
func (l Limits) TreeBytes() int { return l.treeBytes() }

func (l Limits) treeBytes() int {
	if l.MaxTreeBytes > 0 {
		return l.MaxTreeBytes
	}
	return DefaultMaxTreeBytes
}

// ErrInvalid is wrapped by every refusal of a tree, a command or a message.
var ErrInvalid = errors.New("fluid: invalid")

func invalidf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

var (
	idPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	namePattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	bindPattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	reservedKeys = map[string]bool{"id": true, "type": true, "children": true, "on": true, "bind": true, "from": true}
)

// Handler is one entry of a node's "on": the event the gesture sends,
// whether it wakes the agent (RFC HM D2), and its prepared reaction (RFC HM
// §4, Amendment 3): a patch the core applies to the stored tree when the
// person triggers the event, before the event is published, so the next
// screen shows at once.
//
// Exclusive and Claim are RFC IH §6.7's guards against several people
// acting at once (concurrency.go): an exclusive gesture is refused when its
// node changed after the revision the person saw, and a claim gesture
// claims its node for the first person.
type Handler struct {
	Event     string    `json:"event"`
	Wake      bool      `json:"wake,omitempty"`
	Then      []PatchOp `json:"then,omitempty"`
	Exclusive bool      `json:"exclusive,omitempty"`
	Claim     bool      `json:"claim,omitempty"`
	// Effects are what the page plays at the gesture (effect.go).
	Effects []Effect `json:"effects,omitempty"`
	// Share also plays them on the pages of the surface's other people,
	// once the event is accepted.
	Share bool `json:"share,omitempty"`
}

// Node is one node of the tree. Props holds every other key as the agent
// sent it (text, label, value, transition, ...): the shell reads them, the
// core reads only the ones its checks need.
type Node struct {
	ID       string
	Type     string
	Children []*Node
	On       map[string]Handler
	Bind     string
	// From binds props to the surface's data model (RFC HR §2): a prop name
	// to the JSON Pointer its value is read from. The page reads them; the
	// core checks only that each names a prop the type lets bind.
	From  map[string]string
	Props map[string]json.RawMessage
}

// ParseNode decodes and checks the shape of a node and its subtree: ids,
// types, gestures, binds and the props its type requires. Uniqueness and
// size are the tree's checks (Validate).
func ParseNode(raw []byte) (*Node, error) {
	return parseNode(raw, 1)
}

func parseNode(raw []byte, depth int) (*Node, error) {
	if depth > MaxDepth {
		return nil, invalidf("the tree is deeper than %d levels", MaxDepth)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, invalidf("a node must be a JSON object")
	}
	n := &Node{Props: map[string]json.RawMessage{}}
	if err := decodeString(fields, "id", &n.ID); err != nil {
		return nil, err
	}
	if !idPattern.MatchString(n.ID) {
		return nil, invalidf("node id %q: 1-64 of A-Z a-z 0-9 _ -", n.ID)
	}
	if err := decodeString(fields, "type", &n.Type); err != nil {
		return nil, err
	}
	spec, ok := specOf(n.Type)
	if !ok {
		return nil, invalidf("node %q: unknown type %q", n.ID, n.Type)
	}
	if err := decodeString(fields, "bind", &n.Bind); err != nil {
		return nil, err
	}
	if raw, ok := fields["children"]; ok && !isNull(raw) {
		var kids []json.RawMessage
		if err := json.Unmarshal(raw, &kids); err != nil {
			return nil, invalidf("node %q: children must be an array", n.ID)
		}
		for _, k := range kids {
			child, err := parseNode(k, depth+1)
			if err != nil {
				return nil, err
			}
			n.Children = append(n.Children, child)
		}
	}
	if raw, ok := fields["on"]; ok && !isNull(raw) {
		on, err := parseHandlers(raw, n.ID, depth)
		if err != nil {
			return nil, err
		}
		n.On = on
	}
	if raw, ok := fields["from"]; ok && !isNull(raw) {
		from, err := parseFrom(raw, n.ID)
		if err != nil {
			return nil, err
		}
		n.From = from
	}
	for k, v := range fields {
		if !reservedKeys[k] {
			n.Props[k] = v
		}
	}
	if err := checkNode(n, spec); err != nil {
		return nil, err
	}
	return n, nil
}

func checkNode(n *Node, spec typeSpec) error {
	if len(n.Children) > 0 && !spec.container {
		return invalidf("node %q: a %s has no children", n.ID, n.Type)
	}
	for _, gesture := range sortedKeys(n.On) {
		h := n.On[gesture]
		switch {
		case spec.custom:
			// A component names its own gestures; the core cannot know them.
			if !namePattern.MatchString(gesture) {
				return invalidf("node %q: gesture %q: a-z, 0-9 and _, starting with a letter, at most 32", n.ID, gesture)
			}
			// Its events are the component's, not the person's gestures, so
			// they prepare no reaction (RFC HM Amendment 3).
			if len(h.Then) > 0 {
				return invalidf("node %q: a custom component's events carry no then", n.ID)
			}
			if len(h.Effects) > 0 {
				return invalidf("node %q: a custom component's events carry no effects", n.ID)
			}
			// Nor are they the person's to hold to what they saw or to claim
			// with (RFC IH §6.7).
			if h.Exclusive || h.Claim {
				return invalidf("node %q: a custom component's events take no exclusive or claim", n.ID)
			}
		case !spec.gestures[gesture]:
			return invalidf("node %q: a %s has no gesture %q", n.ID, n.Type, gesture)
		}
		if !namePattern.MatchString(h.Event) {
			return invalidf("node %q: event name %q: a-z, 0-9 and _, starting with a letter, at most 32", n.ID, h.Event)
		}
	}
	if n.Bind != "" {
		if spec.value == nil || spec.custom || n.Type == "form" || n.Type == "button" || n.Type == "choice" || n.Type == ThemeSwitchType || n.Type == TypeTabs || n.Type == TypeDialog || n.Type == TypeList || n.Type == TypeTable {
			return invalidf("node %q: a %s cannot bind", n.ID, n.Type)
		}
		if !bindPattern.MatchString(n.Bind) {
			return invalidf("node %q: bind key %q: a letter or _, then letters, digits and _, at most 64", n.ID, n.Bind)
		}
	}
	if err := checkFrom(n, spec); err != nil {
		return err
	}
	if err := checkVisibleTo(n); err != nil {
		return err
	}
	if !spec.custom {
		if err := checkDesignProps(n); err != nil {
			return err
		}
	}
	if spec.check != nil {
		return spec.check(n)
	}
	return nil
}

// MarshalJSON writes the node back in the shape the agent sent, its props
// beside the reserved keys.
func (n *Node) MarshalJSON() ([]byte, error) {
	m := make(map[string]any, len(n.Props)+6)
	for k, v := range n.Props {
		m[k] = v
	}
	m["id"] = n.ID
	m["type"] = n.Type
	if len(n.Children) > 0 {
		m["children"] = n.Children
	}
	if len(n.On) > 0 {
		m["on"] = n.On
	}
	if n.Bind != "" {
		m["bind"] = n.Bind
	}
	if len(n.From) > 0 {
		m["from"] = n.From
	}
	return json.Marshal(m)
}

// UnmarshalJSON is ParseNode, so a stored tree is checked as it is read.
func (n *Node) UnmarshalJSON(raw []byte) error {
	p, err := ParseNode(raw)
	if err != nil {
		return err
	}
	*n = *p
	return nil
}

// clone copies a subtree deeply, so a patch never touches the tree it was
// applied to when it fails.
func (n *Node) clone() *Node {
	c := &Node{ID: n.ID, Type: n.Type, Bind: n.Bind}
	if n.On != nil {
		c.On = make(map[string]Handler, len(n.On))
		for k, v := range n.On {
			v.Then = cloneOps(v.Then)
			c.On[k] = v
		}
	}
	if n.From != nil {
		c.From = make(map[string]string, len(n.From))
		for k, v := range n.From {
			c.From[k] = v
		}
	}
	c.Props = cloneProps(n.Props)
	for _, k := range n.Children {
		c.Children = append(c.Children, k.clone())
	}
	return c
}

func cloneProps(props map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(props))
	for k, v := range props {
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out
}

// cloneOps copies a reaction's then: the core writes what it read from the
// store into a prepared node or update, which must not reach the tree the
// copy was made from.
func cloneOps(ops []PatchOp) []PatchOp {
	if ops == nil {
		return nil
	}
	out := append([]PatchOp(nil), ops...)
	for i := range out {
		if out[i].Node != nil {
			out[i].Node = out[i].Node.clone()
		}
		if out[i].Props != nil {
			out[i].Props = cloneProps(out[i].Props)
		}
	}
	return out
}

// NodeIDs lists the ids of the tree's nodes, depth first.
func NodeIDs(t Tree) []string {
	var out []string
	if t.Root == nil {
		return nil
	}
	walk(t.Root, nil, func(n, _ *Node) bool {
		out = append(out, n.ID)
		return true
	})
	return out
}

// walk visits every node depth first, with its parent (nil for the root).
func walk(n, parent *Node, fn func(n, parent *Node) bool) bool {
	if !fn(n, parent) {
		return false
	}
	for _, k := range n.Children {
		if !walk(k, n, fn) {
			return false
		}
	}
	return true
}

// FindNode is the tree's node with this id; nil when it has none.
func FindNode(t Tree, id string) *Node {
	if t.Root == nil {
		return nil
	}
	n, _ := find(t.Root, id)
	return n
}

// find returns the node with this id and its parent.
func find(root *Node, id string) (node, parent *Node) {
	walk(root, nil, func(n, p *Node) bool {
		if n.ID == id {
			node, parent = n, p
			return false
		}
		return true
	})
	return node, parent
}

func decodeString(fields map[string]json.RawMessage, key string, dst *string) error {
	raw, ok := fields[key]
	if !ok || isNull(raw) {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return invalidf("%s must be a string", key)
	}
	return nil
}

func isNull(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null"
}

// sortedKeys is for messages that list keys, so they read the same each time.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
