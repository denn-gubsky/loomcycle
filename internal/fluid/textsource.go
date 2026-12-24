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
// when a stored tree is read, and lets be what the write leaves as it was.
func checkTexts(root *Node, old stored) (err error) {
	kinds := idKinds(Tree{Root: root})
	walkPrepared(Tree{Root: root}, func(n *Node) {
		raw, ok := n.Props["src"]
		if err != nil || !isText(n) || !ok || isNull(raw) {
			return
		}
		_, ok = parseTextSource(raw)
		switch {
		case !ok && old.unchanged(n, "src"):
		case n.From["text"] != "":
			err = invalidf("node %q: its text comes from src or from the data (from.text), not both", n.ID)
		case !ok:
			err = invalidf("node %q: a %s's src must be {document: {scope: agent, user or tenant, chunk_id}}", n.ID, n.Type)
		}
	}, func(op PatchOp) {
		raw, k := op.Props["src"], kinds[op.ID]
		if err != nil || len(raw) == 0 || isNull(raw) || !k.text {
			return
		}
		switch _, ok := parseTextSource(raw); {
		case ok && k.picture:
			err = invalidf("a reaction updates the src of %q, which is a text in one place and a picture or a clip in another: replace the node instead", op.ID)
		case !ok && !k.picture && !(old.kinds[op.ID] == k && old.sets(op, "src")):
			err = invalidf("a reaction's update of %q: a text's src must be {document: {scope: agent, user or tenant, chunk_id}}", op.ID)
		}
	})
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

// Text is the text the site holds now; ok is false when it holds none.
func (s TextSite) Text() (text string, ok bool) {
	raw, has := s.props["text"]
	return text, has && json.Unmarshal(raw, &text) == nil
}

// Set writes the text read from the source, as JSON, and the revision it was
// read at. The sites of one chunk share the text's bytes. The tree has them
// once EditTexts' write is called.
func (s TextSite) Set(text json.RawMessage, revision int) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(s.props["src"], &fields); err != nil {
		return err
	}
	fields[textRevisionKey] = json.RawMessage(strconv.Itoa(revision))
	src, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	s.props["src"], s.props["text"] = src, text
	return nil
}

// EditTexts lists the texts t takes from the store, in a stable order; write
// puts what the caller set into the tree.
func EditTexts(t Tree) (out []TextSite, write func() error) {
	kinds := idKinds(t)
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
		if updatesText(kinds, op) {
			add(op.Props, op.ID)
		}
	})
	return out, write
}

// idKind is what the nodes of one id are, drawn or prepared: a reaction may
// put a node of another type in one's place.
type idKind struct{ text, picture bool }

func idKinds(t Tree) map[string]idKind {
	out := map[string]idKind{}
	walkPrepared(t, func(n *Node) {
		k := out[n.ID]
		k.text = k.text || isText(n)
		k.picture = k.picture || n.Type == "image" || isClip(n)
		out[n.ID] = k
	}, nil)
	return out
}

// updatesText reports whether a reaction's update sets a text's source, not
// a picture's: some node of its id is a text, or the source carries the
// revision only the core writes, whatever the id's nodes are now.
func updatesText(kinds map[string]idKind, op PatchOp) bool {
	src, ok := parseTextSource(op.Props["src"])
	return ok && (src.Revision > 0 || kinds[op.ID].text)
}

// detachText drops the source of a text whose text an update sets without
// it, here or in a reaction: what the agent writes is its own, never the
// document's.
func detachText(n *Node, fields, props map[string]json.RawMessage) {
	_, text := props["text"]
	_, from := props["from"]
	if _, src := props["src"]; isText(n) && !src && (text || from && fromText(props["from"])) {
		delete(fields, "src")
	}
}

func fromText(raw json.RawMessage) bool {
	var from map[string]json.RawMessage
	return json.Unmarshal(raw, &from) == nil && from["text"] != nil
}
