package fluid

import (
	"encoding/json"
	"strings"
)

// MaxBindings bounds the props one node binds with "from".
const MaxBindings = 32

func props(names ...string) map[string]bool { return gestures(names...) }

// parseFrom reads a node's "from": an object of prop names to JSON
// Pointers into the data model (RFC HR §2). "from" became a reserved key
// with it, so a custom component that used a prop of that name is refused
// here, by a message that names the key.
func parseFrom(raw json.RawMessage, id string) (map[string]string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, invalidf(`node %q: "from" is reserved for data bindings: an object of prop names to JSON Pointers`, id)
	}
	if len(fields) > MaxBindings {
		return nil, invalidf(`node %q: "from" binds %d props, over %d`, id, len(fields), MaxBindings)
	}
	from := make(map[string]string, len(fields))
	for _, prop := range sortedKeys(fields) {
		if reservedKeys[prop] || !bindPattern.MatchString(prop) {
			return nil, invalidf(`node %q: "from" cannot bind %q: name a prop (a letter or _, then letters, digits and _, at most 64)`, id, prop)
		}
		var ptr string
		if err := json.Unmarshal(fields[prop], &ptr); err != nil {
			return nil, invalidf(`node %q: "from"'s %q must be a JSON Pointer string`, id, prop)
		}
		tokens, err := ParsePointer(ptr)
		if err != nil {
			return nil, invalidf(`node %q: "from"'s %q: %s`, id, prop, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
		}
		if len(tokens) == 0 {
			return nil, invalidf(`node %q: "from"'s %q must point under the root, e.g. /weather/temp`, id, prop)
		}
		from[prop] = ptr
	}
	return from, nil
}

// checkFrom refuses a binding of a prop the node's type does not let data
// set. Markdown, pictures, links, gestures and ids never bind: a value a
// third party wrote is drawn only as text, a number or a shape. A custom
// component binds nothing: its own code can emit what it holds back to the
// agent as an event, and some of what it could hold leaves by paths no
// policy closes (WebRTC, DNS prefetch), so the data model, which reaches
// the agent only when it asks and fenced, never reaches its frame (owner
// ruling 2026-12-12, after the component leak review).
func checkFrom(n *Node, spec typeSpec) error {
	if len(n.From) == 0 {
		return nil
	}
	if spec.custom {
		return invalidf(`node %q: a custom component binds no data: drop "from" and pass the values it needs as its props`, n.ID)
	}
	if len(spec.bindable) == 0 && n.Type == "chart" {
		return invalidf(`node %q: a chart binds through its series: give each series' points a JSON Pointer, and drop "from"`, n.ID)
	}
	if len(spec.bindable) == 0 {
		return invalidf(`node %q: a %s binds no props: drop "from"`, n.ID, n.Type)
	}
	for _, prop := range sortedKeys(n.From) {
		if !spec.bindable[prop] {
			return invalidf(`node %q: a %s cannot bind %q from data; it binds %s`, n.ID, n.Type, prop, strings.Join(sortedKeys(spec.bindable), ", "))
		}
	}
	return nil
}
