package fluid

import (
	"errors"
	"strings"
	"testing"
)

// dialTree draws one custom component, which declares one waking event, and
// a plain choice beside it.
const dialTree = `{"id":"s","type":"screen","children":[
  {"id":"dial","type":"x-dial","label":"Volume","steps":[1,2,3],"on":{"turn":{"event":"turn","wake":true}}},
  {"id":"ok","type":"choice","value":true,"on":{"press":{"event":"choose"}}}
]}`

// RFC HM §6, Amendment 3: a node of type x-<name> takes any props and names
// its own gestures; it cannot bind, hold children or carry a reaction.
func TestParseNode_TakesACustomComponent(t *testing.T) {
	n := mustNode(t, `{"id":"d","type":"x-color-wheel-2","anything":{"deep":[1,"x"]},"on":{"pick":{"event":"pick"},"drag_end":{"event":"moved","wake":true}}}`)
	if n.Type != "x-color-wheel-2" || len(n.On) != 2 || string(n.Props["anything"]) != `{"deep":[1,"x"]}` {
		t.Fatalf("parsed %+v", n)
	}
	if name, ok := ComponentName(n.Type); !ok || name != "color-wheel-2" {
		t.Errorf("ComponentName = %q, %v", name, ok)
	}
	cases := []struct{ name, raw, want string }{
		{"upper case", `{"id":"d","type":"x-Dial"}`, "unknown type"},
		{"empty name", `{"id":"d","type":"x-"}`, "unknown type"},
		{"too long", `{"id":"d","type":"x-` + strings.Repeat("a", 49) + `"}`, "unknown type"},
		{"a dot", `{"id":"d","type":"x-a.b"}`, "unknown type"},
		{"children", `{"id":"d","type":"x-dial","children":[{"id":"t","type":"text"}]}`, "has no children"},
		{"bind", `{"id":"d","type":"x-dial","bind":"v"}`, "cannot bind"},
		{"bad gesture", `{"id":"d","type":"x-dial","on":{"Turn":{"event":"turn"}}}`, `gesture "Turn"`},
		{"bad event", `{"id":"d","type":"x-dial","on":{"turn":{"event":"Turn"}}}`, "event name"},
		{"a reaction", `{"id":"d","type":"x-dial","on":{"turn":{"event":"turn","then":[{"op":"remove","id":"x"}]}}}`, "carry no then"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseNode([]byte(c.raw))
			wantInvalid(t, err, c.want)
		})
	}
}

// A component's event is checked by the declared name and the value's size
// only (RFC HM §5).
func TestCheckMessage_ChecksAComponentsEventByNameAndSize(t *testing.T) {
	tr := rendered(t, dialTree)
	ev := func(name, value string) string {
		return `{"fluid":1,"kind":"event","rev":1,"node":"dial","name":"` + name + `","value":` + value + `}`
	}
	for _, v := range []string{`42`, `{"any":["shape"]}`, `null`, `"` + strings.Repeat("a", MaxComponentValueBytes-2) + `"`} {
		if err := CheckMessage(tr, ChannelEvents, []byte(ev("turn", v))); err != nil {
			t.Errorf("value %.40s: %v", v, err)
		}
	}
	wantInvalid(t, CheckMessage(tr, ChannelEvents, []byte(ev("turn", `"`+strings.Repeat("a", MaxComponentValueBytes)+`"`))), "over")
	wantInvalid(t, CheckMessage(tr, ChannelEvents, []byte(ev("spin", `1`))), "declares no event")
	wantInvalid(t, CheckMessage(tr, ChannelInput, []byte(ev("turn", `1`))), "other channel")
}

func TestNodeComponent_TellsAComponentFromTheCatalog(t *testing.T) {
	tr := rendered(t, dialTree)
	if name, ok, err := NodeComponent(tr, "dial"); err != nil || !ok || name != "dial" {
		t.Errorf("dial: %q %v %v", name, ok, err)
	}
	if _, ok, err := NodeComponent(tr, "ok"); err != nil || ok {
		t.Errorf("ok: %v %v", ok, err)
	}
	if _, _, err := NodeComponent(tr, "gone"); !errors.Is(err, ErrNoNode) {
		t.Errorf("gone: %v", err)
	}
	if !UsesComponent(tr, "dial") || UsesComponent(tr, "slider") || UsesComponent(Tree{}, "dial") {
		t.Error("UsesComponent")
	}
}
