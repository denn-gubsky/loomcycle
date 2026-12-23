package fluid

import (
	"encoding/json"
	"strconv"
)

// Text from the store (RFC IR §4.10). A text or markdown node may take its
// text from a document's chunk: {"src": {"document": {scope, chunk_id}}}. The
// Surface tool reads the chunk with the run's authority when the tree
// arrives and writes the body as the node's text and the chunk's revision
// into src, so the page, the members and a parked surface need no more.

// textRevisionKey is the chunk's revision the core writes beside a text's
// source.
const textRevisionKey = "revision"

func isText(n *Node) bool { return n.Type == "text" || n.Type == "markdown" }

// checkTexts holds the text sources of a tree being written, its prepared
// reactions' nodes included, to their shape. Like checkImages it never runs
// when a stored tree is read.
func checkTexts(root *Node) (err error) {
	walkPrepared(Tree{Root: root}, func(n *Node) {
		raw, ok := n.Props["src"]
		switch {
		case err != nil || !isText(n) || !ok || isNull(raw):
		case n.From["text"] != "":
			err = invalidf("node %q: its text comes from src or from the data (from.text), not both", n.ID)
		default:
			if _, ok := parseTextSource(raw); !ok {
				err = invalidf("node %q: a %s's src must be {document: {scope: agent, user or tenant, chunk_id}}", n.ID, n.Type)
			}
		}
	}, nil)
	return err
}

// TextSource is the chunk a node's text is read from. Revision is the one
// the core read, 0 when it has not yet.
type TextSource struct {
	Scope    string
	ChunkID  string
	Revision int
}

func parseTextSource(raw json.RawMessage) (TextSource, bool) {
	var src struct {
		Document json.RawMessage `json:"document"`
		Revision *int            `json:"revision"`
	}
	var d struct {
		Scope   string `json:"scope"`
		ChunkID string `json:"chunk_id"`
	}
	if !strictObject(raw, &src, SourceDocument, textRevisionKey) || !strictObject(src.Document, &d, "scope", "chunk_id") ||
		!oneOf(d.Scope, sourceScopes...) || !sourceRef.MatchString(d.ChunkID) {
		return TextSource{}, false
	}
	out := TextSource{Scope: d.Scope, ChunkID: d.ChunkID}
	if src.Revision != nil {
		if *src.Revision < 1 {
			return TextSource{}, false
		}
		out.Revision = *src.Revision
	}
	return out, true
}

// TextSite is where a tree takes a text from the store: a drawn node, a node
// a prepared reaction would put, or a reaction's update.
type TextSite struct {
	Node   string
	Source TextSource
	props  map[string]json.RawMessage
}

// Text is the text the site holds now.
func (s TextSite) Text() string {
	var t string
	_ = json.Unmarshal(s.props["text"], &t)
	return t
}

// Set writes the text read from the source and the revision it was read at.
// The tree has them once EditTexts' write is called.
func (s TextSite) Set(text string, revision int) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(s.props["src"], &fields); err != nil {
		return err
	}
	fields[textRevisionKey] = json.RawMessage(strconv.Itoa(revision))
	src, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	body, err := json.Marshal(text)
	if err != nil {
		return err
	}
	s.props["src"], s.props["text"] = src, body
	return nil
}

// EditTexts lists the texts t takes from the store, in a stable order; write
// puts what the caller set into the tree.
func EditTexts(t Tree) (out []TextSite, write func() error) {
	texts := textNodes(t)
	add := func(props map[string]json.RawMessage, id string) {
		if src, ok := parseTextSource(props["src"]); ok {
			out = append(out, TextSite{Node: id, Source: src, props: props})
		}
	}
	write = walkPrepared(t, func(n *Node) {
		if isText(n) {
			add(n.Props, n.ID)
		}
	}, func(op PatchOp) {
		if texts[op.ID] {
			add(op.Props, op.ID)
		}
	})
	return out, write
}

// textNodes are the ids whose every node, drawn or prepared, is a text: a
// reaction's update of one sets a text's src, not a picture's.
func textNodes(t Tree) map[string]bool {
	out := map[string]bool{}
	walkPrepared(t, func(n *Node) {
		was, seen := out[n.ID]
		out[n.ID] = isText(n) && (was || !seen)
	}, nil)
	return out
}
