package fluid

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// RFC HR §2: a node binds the props its type lists to pointers into the
// data model; the literal prop stays as the placeholder.
func TestParseNode_TakesFromOnTheTypesBindableProps(t *testing.T) {
	for _, raw := range []string{
		`{"id":"a","type":"text","text":"—","from":{"text":"/weather/kyiv/summary"}}`,
		`{"id":"a","type":"heading","from":{"text":"/title"}}`,
		`{"id":"a","type":"progress","value":0,"from":{"value":"/job/done"}}`,
		`{"id":"a","type":"badge","text":"?","from":{"text":"/status/0"}}`,
		`{"id":"a","type":"text","from":{"text":"/a~1b/m~0n"}}`,
		`{"id":"a","type":"text","from":null}`,
		// A custom component with no binding, or a null one.
		`{"id":"a","type":"x-dial","label":"Vol","from":null}`,
	} {
		if _, err := ParseNode([]byte(raw)); err != nil {
			t.Errorf("ParseNode(%s): %v", raw, err)
		}
	}
	n := mustNode(t, `{"id":"a","type":"text","text":"—","from":{"text":"/w"}}`)
	if n.From["text"] != "/w" || string(n.Props["text"]) != `"—"` {
		t.Fatalf("from %v, props %v", n.From, n.Props)
	}
	if _, ok := n.Props["from"]; ok {
		t.Fatal("from was kept as a prop")
	}
}

func TestParseNode_RefusesFromOnPropsTheTypeDoesNotBind(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"markdown", `{"id":"a","type":"markdown","from":{"text":"/md"}}`, "binds no props"},
		{"image file", `{"id":"a","type":"image","from":{"file":"/f"}}`, "binds no props"},
		{"image svg", `{"id":"a","type":"image","from":{"svg":"/s"}}`, "binds no props"},
		{"a button's label", `{"id":"a","type":"button","from":{"label":"/l"}}`, "binds no props"},
		{"a layout", `{"id":"a","type":"stack","from":{"gap":"/g"}}`, "binds no props"},
		{"text's tone", `{"id":"a","type":"text","from":{"tone":"/t"}}`, `cannot bind "tone"`},
		{"progress max", `{"id":"a","type":"progress","from":{"max":"/m"}}`, `cannot bind "max"`},
		{"an id", `{"id":"a","type":"text","from":{"id":"/i"}}`, `cannot bind "id"`},
		{"a gesture", `{"id":"a","type":"x-dial","from":{"on":"/o"}}`, `cannot bind "on"`},
		{"a bind key", `{"id":"a","type":"x-dial","from":{"bind":"/b"}}`, `cannot bind "bind"`},
		{"from itself", `{"id":"a","type":"x-dial","from":{"from":"/f"}}`, `cannot bind "from"`},
		{"a bad prop name", `{"id":"a","type":"x-dial","from":{"a-b":"/f"}}`, `cannot bind "a-b"`},
		{"not a pointer string", `{"id":"a","type":"text","from":{"text":5}}`, "JSON Pointer string"},
		{"no leading slash", `{"id":"a","type":"text","from":{"text":"w"}}`, "must start with /"},
		{"a bad escape", `{"id":"a","type":"text","from":{"text":"/a~2"}}`, "~ must be followed"},
		{"the root", `{"id":"a","type":"text","from":{"text":""}}`, "under the root"},
		{"too long", `{"id":"a","type":"text","from":{"text":"/` + strings.Repeat("x", MaxPointerBytes) + `"}}`, "bytes, over"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseNode([]byte(c.raw))
			wantInvalid(t, err, c.want)
		})
	}
	many := map[string]string{}
	for i := 0; i <= MaxBindings; i++ {
		many[fmt.Sprintf("p%d", i)] = "/v"
	}
	b, _ := json.Marshal(map[string]any{"id": "a", "type": "x-dial", "from": many})
	_, err := ParseNode(b)
	wantInvalid(t, err, "over 32")
}

// A custom component binds no data, on its first render or by a later
// patch: its own code could emit what it was handed back to the agent as an
// event, so feed data, which reaches the agent only when it asks and fenced,
// would reach it unasked (ruling 2026-12-12).
func TestParseNode_RefusesFromOnACustomComponent(t *testing.T) {
	_, err := ParseNode([]byte(`{"id":"a","type":"x-dial","label":"Vol","from":{"value":"/vol"}}`))
	wantInvalid(t, err, "a custom component binds no data")

	tr := rendered(t, `{"id":"s","type":"stack","children":[{"id":"d","type":"x-dial","label":"Vol"}]}`)
	c, err := ParseCommand([]byte(`{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"d","props":{"from":{"value":"/vol"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = Apply(tr, c, Limits{})
	wantInvalid(t, err, "a custom component binds no data")
}

// Compatibility: "from" is reserved now, so a custom component that used a
// prop of that name is refused by a message that names the key.
func TestParseNode_RefusesACustomComponentsPropNamedFrom(t *testing.T) {
	for _, raw := range []string{
		`{"id":"a","type":"x-route-map","from":"Kyiv","to":"Lviv"}`,
		`{"id":"a","type":"x-route-map","from":["Kyiv"]}`,
		`{"id":"a","type":"x-route-map","from":{"city":"Kyiv"}}`,
	} {
		_, err := ParseNode([]byte(raw))
		wantInvalid(t, err, `"from"`)
	}
}

func TestNode_FromRoundTripsAndSurvivesAnUpdate(t *testing.T) {
	raw := `{"id":"s","type":"stack","children":[{"id":"t","type":"text","text":"—","from":{"text":"/w/t"}}]}`
	n := mustNode(t, raw)
	b, _ := json.Marshal(n)
	if !sameJSON(b, json.RawMessage(raw)) {
		t.Fatalf("round trip changed the tree:\n%s", b)
	}
	tr := rendered(t, raw)
	// An update of another prop keeps the binding.
	c, err := ParseCommand([]byte(`{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"t","props":{"tone":"muted"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	next, err := Apply(tr, c, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := find(next.Root, "t"); got.From["text"] != "/w/t" {
		t.Fatalf("the update dropped from: %v", got.From)
	}
	// A clone is deep: changing the patched tree leaves the first alone.
	// The patch touches another node, so "t" is only cloned, not re-read.
	c, _ = ParseCommand([]byte(`{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"s","props":{"gap":4}}]}`))
	if next, err = Apply(tr, c, Limits{}); err != nil {
		t.Fatal(err)
	}
	got, _ := find(next.Root, "t")
	got.From["text"] = "/moved"
	if orig, _ := find(tr.Root, "t"); orig.From["text"] != "/w/t" {
		t.Fatal("the patched tree shares its bindings with the first")
	}
	// Setting from to null removes it; setting it to a prop the type does
	// not bind is refused.
	c, _ = ParseCommand([]byte(`{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"t","props":{"from":null}}]}`))
	if next, err = Apply(tr, c, Limits{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := find(next.Root, "t"); got.From != nil {
		t.Fatalf("from is still %v", got.From)
	}
	c, _ = ParseCommand([]byte(`{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"t","props":{"from":{"tone":"/x"}}}]}`))
	_, err = Apply(tr, c, Limits{})
	wantInvalid(t, err, `cannot bind "tone"`)
}

// A prepared reaction's update is checked for from's shape when the tree
// is read, and for the type's props when it applies.
func TestParseNode_ChecksAReactionsFromShape(t *testing.T) {
	raw := `{"id":"b","type":"button","on":{"press":{"event":"go","then":[{"op":"update","id":"t","props":{"from":{"text":"no-slash"}}}]}}}`
	_, err := ParseNode([]byte(raw))
	wantInvalid(t, err, "must start with /")
}
