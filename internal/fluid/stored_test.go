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

func applyJSON(t *testing.T, tr Tree, command string) (Tree, error) {
	t.Helper()
	c, err := ParseCommand([]byte(command))
	if err != nil {
		t.Fatalf("%s: %v", command, err)
	}
	return Apply(tr, c, Limits{})
}

// TestStoredTree_AWriteIsHeldToTheRules: letting stored values be opens no
// way for a new one.
func TestStoredTree_AWriteIsHeldToTheRules(t *testing.T) {
	const badImage = `{"id": "n", "type": "image", "src": {"file": "../../.env"}, "width": 320}`
	nested := `{"fluid": 1, "kind": "render", "tree": {"id": "r", "type": "stack", "children": [
		{"id": "b1", "type": "button", "label": "1", "on": {"press": {"event": "go", "then": [{"op": "update", "id": "b2", "props": {"on": {"press": {"event": "go2", "then": [
			{"op": "insert", "parent": "r", "node": ` + badImage + `}]}}}}]}}},
		{"id": "b2", "type": "button", "label": "2"}]}}`
	if _, err := applyJSON(t, Tree{}, nested); err == nil {
		t.Error("a bad image in a reaction another reaction sets was taken: the next write would count it as stored")
	}

	if _, err := applyJSON(t, Tree{}, `{"fluid": 1, "kind": "render", "tree": {"id": "b", "type": "button", "label": "Go", "on": {"press": {"event": "go", "then": [
		{"op": "replace", "id": "b", "node": {"id": "g", "type": "table", "columns": [{"key": "a"}], "src": "x"}}]}}}}`); err == nil {
		t.Error("a table with a bad src was taken in a reaction")
	}

	tr, err := applyJSON(t, Tree{}, `{"fluid": 1, "kind": "render", "tree": {"id": "r", "type": "stack", "children": [
		{"id": "i", "type": "image", "emoji": "x"},
		{"id": "t", "type": "text", "text": "a"},
		{"id": "d", "type": "text", "text": "a", "src": {"document": {"scope": "user", "chunk_id": "c1"}, "revision": 3}},
		{"id": "b", "type": "button", "label": "Go", "on": {"press": {"event": "go", "then": [{"op": "update", "id": "i", "props": {"src": {"file": "a.png"}}}]}}}]}}`)
	if err != nil {
		t.Fatal(err)
	}
	for name, op := range map[string]string{
		"a width that is no number a float holds": `{"op": "update", "id": "i", "props": {"width": 1e999}}`,
		"an image src that is none":               `{"op": "update", "id": "i", "props": {"src": 1e999, "emoji": null}}`,
		"a text src that is none":                 `{"op": "update", "id": "t", "props": {"src": 1e999}}`,
		"a text from both src and the data":       `{"op": "update", "id": "d", "props": {"src": {"document": {"scope": "user", "chunk_id": "c1"}, "revision": 3}, "from": {"text": "/x"}}}`,
		"a text where a reaction sets a picture":  `{"op": "replace", "id": "i", "node": {"id": "i", "type": "text", "text": "a"}}`,
	} {
		if _, err := applyJSON(t, tr, `{"fluid": 1, "kind": "patch", "ops": [`+op+`]}`); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

// TestStoredTree_DeepReactionsStayAsDeepAsTheyWere: the bound on reactions
// set by reactions came after trees were stored without it.
func TestStoredTree_DeepReactionsStayAsDeepAsTheyWere(t *testing.T) {
	button := func(deep int) string {
		on := `{"press": {"event": "go"}}`
		for range deep {
			on = `{"press": {"event": "go", "then": [{"op": "update", "id": "b", "props": {"on": ` + on + `}}]}}`
		}
		return `{"id": "b", "type": "button", "label": "Go", "on": ` + on + `}`
	}
	const stands = maxNestedReactions + 2
	tr, err := ParseTree([]byte(`{"rev": 1, "root": {"id": "r", "type": "stack", "children": [` + button(stands) + `, {"id": "h", "type": "heading", "text": "a"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		op string
		ok bool
	}{
		"another node":       {`{"op": "update", "id": "h", "props": {"text": "b"}}`, true},
		"no deeper":          {`{"op": "replace", "id": "b", "node": ` + button(stands) + `}`, true},
		"deeper than it was": {`{"op": "replace", "id": "b", "node": ` + button(stands+1) + `}`, false},
	} {
		if _, err := applyJSON(t, tr, `{"fluid": 1, "kind": "patch", "ops": [`+c.op+`]}`); (err == nil) != c.ok {
			t.Errorf("%s: %v; want taken %v", name, err, c.ok)
		}
	}
	if _, _, err := React(tr, "b", "go", Limits{}); err != nil {
		t.Errorf("its own reaction: %v", err)
	}
	if _, err := applyJSON(t, Tree{}, `{"fluid": 1, "kind": "render", "tree": `+button(stands)+`}`); err == nil {
		t.Error("a new tree was taken over the bound")
	}
}
