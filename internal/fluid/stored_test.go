package fluid

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestStoredTree_AnOldValueIsLetBeOnlyWhereItStands: what a write changes is
// held to the rules, on the very node that holds an old value too.
func TestStoredTree_AnOldValueIsLetBeOnlyWhereItStands(t *testing.T) {
	tr, err := ParseTree([]byte(`{"rev": 1, "root": {"id": "r", "type": "stack", "children": [
		{"id": "i", "type": "image", "emoji": "x", "width": 320},
		{"id": "t", "type": "text", "text": "a", "src": "old"},
		{"id": "g", "type": "table", "columns": [{"key": "a", "label": "A"}], "src": "old"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ ops, want string }{
		"another prop of the image":  {`{"op": "update", "id": "i", "props": {"alt": "a cat"}}`, ""},
		"the old width fixed":        {`{"op": "update", "id": "i", "props": {"width": "md"}}`, ""},
		"another bad width":          {`{"op": "update", "id": "i", "props": {"width": 400}}`, "width must be"},
		"a bad src on the image":     {`{"op": "update", "id": "i", "props": {"src": "y"}}`, "image with src"},
		"a new image with the width": {`{"op": "insert", "parent": "r", "node": {"id": "j", "type": "image", "emoji": "x", "width": 320}}`, "width must be"},
		"another bad text src":       {`{"op": "update", "id": "t", "props": {"src": "new"}}`, "src must be"},
		"another bad table src":      {`{"op": "update", "id": "g", "props": {"src": "new"}}`, "src must be"},
	} {
		cmd, err := ParseCommand([]byte(`{"fluid": 1, "kind": "patch", "ops": [` + c.ops + `]}`))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_, err = Apply(tr, cmd, Limits{})
		if (c.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v; want %q", name, err, c.want)
		}
	}
	// A render's nodes are all the agent's, the same old value included.
	raw, _ := json.Marshal(tr.Root)
	cmd, err := ParseCommand([]byte(`{"fluid": 1, "kind": "render", "tree": ` + string(raw) + `}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(tr, cmd, Limits{}); err == nil {
		t.Error("a render was taken with an image width no rule allows")
	}
}
