package fluid

import "encoding/json"

// HideSources takes out of t, in place, where its nodes' media, texts and
// rows were read from: a document's chunk, a volume's or the inbox's path, a
// query. A page and an agent member need only what was read (the hash, the
// text, the rows); the source stays in the stored tree, for the agent that
// wrote it (RFC IR §4.2). t is a tree the caller parsed for this answer.
func HideSources(t Tree) error {
	hide := func(props map[string]json.RawMessage) {
		for _, k := range []string{"src", "poster"} {
			if raw, ok := props[k]; ok {
				if left := withoutSource(raw); left == nil {
					delete(props, k)
				} else {
					props[k] = left
				}
			}
		}
		for _, k := range []string{"sources", "captions"} {
			var list []map[string]json.RawMessage
			if json.Unmarshal(props[k], &list) != nil {
				continue
			}
			for _, e := range list {
				if raw, ok := e["src"]; ok {
					if left := withoutSource(raw); left != nil {
						e["src"] = left
					} else {
						delete(e, "src")
					}
				}
			}
			if b, err := json.Marshal(list); err == nil {
				props[k] = b
			}
		}
	}
	return walkPrepared(t, func(n *Node) {
		if _, custom := ComponentName(n.Type); !custom { // its props are its own
			hide(n.Props)
		}
	}, func(op PatchOp) { hide(op.Props) })()
}

// withoutSource is a source without what it was read from: a pinned file's
// hash and length, nil for a text's or a table's, and anything else as it is.
func withoutSource(raw json.RawMessage) json.RawMessage {
	if _, ok := parseRowSource(raw); ok {
		return nil
	}
	if src, ok := ParseSource(raw); ok {
		if !src.IsStore() {
			return raw
		}
		if src.Media == "" {
			return nil
		}
		b, err := WithMedia(json.RawMessage(`{}`), src.Media, src.DurationMS)
		if err != nil {
			return nil
		}
		return b
	}
	if _, ok := parseTextSource(raw); ok {
		return nil
	}
	return raw
}
