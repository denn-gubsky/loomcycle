package fluid

import (
	"encoding/json"
	"fmt"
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

// TestStoredTree_ANumberOverTheBoundsIsStillItself: sameJSON finds a number
// it will not read exactly equal to none, itself included.
func TestStoredTree_ANumberOverTheBoundsIsStillItself(t *testing.T) {
	for _, node := range []string{
		`{"id": "n", "type": "image", "emoji": "x", "width": 1e999}`,
		`{"id": "n", "type": "image", "emoji": "x", "width": 1` + strings.Repeat("0", 120) + `}`,
		`{"id": "n", "type": "text", "text": "a", "src": [1e500]}`,
	} {
		tr, err := ParseTree([]byte(`{"rev": 1, "root": {"id": "r", "type": "stack", "children": [` + node + `, {"id": "h", "type": "heading", "text": "a"}]}}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := applyJSON(t, tr, `{"fluid": 1, "kind": "patch", "ops": [{"op": "update", "id": "h", "props": {"text": "b"}}]}`); err != nil {
			t.Errorf("%.60s: %v", node, err)
		}
	}
}

// TestStoredTree_AChangedPropIsJudgedAlone: a person's reaction that swaps the
// picture of a stored image is not refused for the props it leaves.
func TestStoredTree_AChangedPropIsJudgedAlone(t *testing.T) {
	for _, c := range []struct {
		image, props string
		ok           bool
	}{
		{`"file": "a.png", "width": 320`, `{"file": "b.png"}`, true},
		{`"emoji": "x", "width": "100%"`, `{"emoji": "y"}`, true},
		{`"emoji": "x", "src": "https://example.com/y.png"`, `{"emoji": "y"}`, true},
		{`"emoji": "x", "src": "https://example.com/y.png"`, `{"file": "b.png"}`, true},
		{`"emoji": "x", "width": 320, "fit": "old"`, `{"src": {"file": "b.png"}, "emoji": null}`, true},
		{`"emoji": "x", "width": 320`, `{"src": {"file": "../b.png"}, "emoji": null}`, false},
		{`"emoji": "x", "width": 320`, `{"src": {"file": "b.png"}}`, false},
		{`"src": {"file": "a.png"}`, `{"emoji": "y"}`, false},
		{`"emoji": "x", "width": 320`, `{"fit": 320}`, false},
	} {
		tr, err := ParseTree([]byte(`{"rev": 1, "root": {"id": "r", "type": "stack", "children": [{"id": "i", "type": "image", ` + c.image + `},
			{"id": "b", "type": "button", "label": "Go", "on": {"press": {"event": "go", "then": [{"op": "update", "id": "i", "props": ` + c.props + `}]}}}]}}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := React(tr, "b", "go", Limits{}); (err == nil) != c.ok {
			t.Errorf("{%s} + %s by a reaction: %v; want taken %v", c.image, c.props, err, c.ok)
		}
		if _, err := applyJSON(t, tr, `{"fluid": 1, "kind": "patch", "ops": [{"op": "update", "id": "i", "props": `+c.props+`}]}`); (err == nil) != c.ok {
			t.Errorf("{%s} + %s by a patch: %v; want taken %v", c.image, c.props, err, c.ok)
		}
	}
}

// TestStoredTree_HoweverManyOldNodesShareAnID: every reaction may put its own
// old node under one id, after nodes of another type too.
func TestStoredTree_HoweverManyOldNodesShareAnID(t *testing.T) {
	var buttons []string
	for i := range 40 {
		buttons = append(buttons, fmt.Sprintf(`{"id": "b%d", "type": "button", "label": "Go", "on": {"press": {"event": "go", "then": [{"op": "replace", "id": "i", "node": {"id": "i", "type": "text", "text": "%d", "src": "old text"}}]}}},
			{"id": "c%d", "type": "button", "label": "Go", "on": {"press": {"event": "go", "then": [{"op": "replace", "id": "i", "node": {"id": "i", "type": "image", "emoji": "x", "src": "https://example.com/%d.png"}}]}}}`, i, i, i, i))
	}
	tr, err := ParseTree([]byte(`{"rev": 1, "root": {"id": "r", "type": "stack", "children": [` + strings.Join(buttons, ",") + `,
		{"id": "i", "type": "image", "emoji": "x", "width": 320}, {"id": "h", "type": "heading", "text": "a"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applyJSON(t, tr, `{"fluid": 1, "kind": "patch", "ops": [{"op": "update", "id": "h", "props": {"text": "b"}}]}`); err != nil {
		t.Errorf("a patch elsewhere: %v", err)
	}
	if _, err := applyJSON(t, tr, `{"fluid": 1, "kind": "patch", "ops": [{"op": "update", "id": "i", "props": {"src": "https://example.com/new.png"}}]}`); err == nil {
		t.Error("a new bad src was taken")
	}
	// What the text of that id held is not what the image held.
	if _, err := applyJSON(t, tr, `{"fluid": 1, "kind": "patch", "ops": [{"op": "replace", "id": "i", "node": {"id": "i", "type": "image", "emoji": null, "src": "old text"}}]}`); err == nil {
		t.Error("a bad src only a text of the id held was taken")
	}
}

// TestStoredTree_HoweverManyOldUpdatesShareAnID is the same of the updates
// reactions prepare.
func TestStoredTree_HoweverManyOldUpdatesShareAnID(t *testing.T) {
	var buttons []string
	for i := range 40 {
		buttons = append(buttons, fmt.Sprintf(`{"id": "b%d", "type": "button", "label": "Go", "on": {"press": {"event": "go", "then": [{"op": "update", "id": "t", "props": {"src": "old %d"}}]}}}`, i, i))
	}
	tr, err := ParseTree([]byte(`{"rev": 1, "root": {"id": "r", "type": "stack", "children": [` + strings.Join(buttons, ",") + `,
		{"id": "t", "type": "text", "text": "a"}, {"id": "h", "type": "heading", "text": "a"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applyJSON(t, tr, `{"fluid": 1, "kind": "patch", "ops": [{"op": "update", "id": "h", "props": {"text": "b"}}]}`); err != nil {
		t.Errorf("a patch elsewhere: %v", err)
	}
	if _, err := applyJSON(t, tr, `{"fluid": 1, "kind": "patch", "ops": [{"op": "insert", "parent": "r", "index": 0, "node": {"id": "n", "type": "button", "label": "Go", "on": {"press": {"event": "go", "then": [{"op": "update", "id": "t", "props": {"src": "new"}}]}}}}]}`); err == nil || !strings.Contains(err.Error(), "a text's src must be") {
		t.Errorf("a new update with a bad src: %v", err)
	}
}

// TestMeaning_IsOneTextForEveryWayToWriteAValue: it agrees with sameJSON, and
// finds a number over the bounds equal to itself only.
func TestMeaning_IsOneTextForEveryWayToWriteAValue(t *testing.T) {
	values := []string{`1`, `1.0`, `10e-1`, `"1"`, `"n1"`, `"s1"`, `true`, `"true"`, `false`, `0`, `-0`, `""`, `[]`, `{}`, `[1]`, `[1.0]`, `["1"]`, `[[1]]`,
		`{"a": 1, "b": 2}`, `{"b":2.0,"a":1}`, `{"a": "1", "b": 2}`, `{"a": null}`, `[null]`, `"null"`, `0.1`, `1e-1`, `"\u0061"`, `"a"`, `12345678901234567890`, `12345678901234567891`}
	for _, a := range values {
		for _, b := range values {
			x, y := json.RawMessage(a), json.RawMessage(b)
			if got, want := meaning(x) == meaning(y), sameJSON(x, y); got != want {
				t.Errorf("%s and %s have one meaning: %v; sameJSON: %v", a, b, got, want)
			}
		}
	}
	for _, c := range []struct {
		a, b string
		same bool
	}{{`null`, ``, true}, {` null `, `null`, true}, {`1e999`, `1e999`, true}, {`[1e999]`, `[ 1e999 ]`, true}, {`1e999`, `1e998`, false}, {`1e999`, `null`, false}, {`"?"`, ``, false}} {
		if got := meaning(json.RawMessage(c.a)) == meaning(json.RawMessage(c.b)); got != c.same {
			t.Errorf("%q and %q have one meaning: %v", c.a, c.b, got)
		}
	}
}
