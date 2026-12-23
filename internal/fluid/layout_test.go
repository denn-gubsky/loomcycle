package fluid

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// panels is a tabs' children: n panels, each a text with a label.
func panels(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"id":"p%d","type":"text","label":"Tab %d","text":"%d"}`, i, i, i)
	}
	return `[` + strings.Join(parts, ",") + `]`
}

// RFC HM Amendment 5, §A5.4: what the catalog refuses of the layout nodes.
func TestParseNode_RefusesLayoutPropsOutsideTheirRules(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"tabs over 12 panels", `{"id":"t","type":"tabs","children":` + panels(13) + `}`, "at most 12 panels"},
		{"tabs panel without a label", `{"id":"t","type":"tabs","children":[{"id":"a","type":"text","text":"x"}]}`, `panel "a" of a tabs needs a label`},
		{"tabs panel that is a sound", `{"id":"t","type":"tabs","children":[{"id":"a","type":"sound","label":"Ding","src":{"file":"a.mp3"}}]}`, "cannot be a panel"},
		{"tabs panel label empty", `{"id":"t","type":"tabs","children":[{"id":"a","type":"text","label":""}]}`, "needs a label"},
		{"tabs panel label a number", `{"id":"t","type":"tabs","children":[{"id":"a","type":"stack","label":3}]}`, "needs a label"},
		{"tabs panel label too long", `{"id":"t","type":"tabs","children":[{"id":"a","type":"stack","label":"` + strings.Repeat("x", MaxLabel+1) + `"}]}`, "needs a label"},
		{"tabs selected past its panels", `{"id":"t","type":"tabs","selected":2,"children":` + panels(2) + `}`, "index of one of its 2 panels"},
		{"tabs selected negative", `{"id":"t","type":"tabs","selected":-1,"children":` + panels(2) + `}`, "index of one"},
		{"tabs selected not whole", `{"id":"t","type":"tabs","selected":0.5,"children":` + panels(2) + `}`, "index of one"},
		{"tabs selected a string", `{"id":"t","type":"tabs","selected":"0","children":` + panels(2) + `}`, "index of one"},
		{"tabs selected huge", `{"id":"t","type":"tabs","selected":1e300,"children":` + panels(2) + `}`, "index of one"},
		{"empty tabs selects only 0", `{"id":"t","type":"tabs","selected":1}`, "index of one of its 0 panels"},
		{"tabs has no press", `{"id":"t","type":"tabs","on":{"press":{"event":"x"}}}`, "no gesture"},
		{"tabs cannot bind", `{"id":"t","type":"tabs","bind":"tab"}`, "cannot bind"},
		{"section without a title", `{"id":"s","type":"section"}`, "a section needs a title"},
		{"section open not bool", `{"id":"s","type":"section","title":"More","open":"yes"}`, "open must be a boolean"},
		{"section has no gesture", `{"id":"s","type":"section","title":"More","on":{"change":{"event":"x"}}}`, "no gesture"},
		{"dialog open not bool", `{"id":"d","type":"dialog","open":1}`, "open must be a boolean"},
		{"dialog title not text", `{"id":"d","type":"dialog","title":{"a":1}}`, "title must be a string"},
		{"dialog has no press", `{"id":"d","type":"dialog","on":{"press":{"event":"x"}}}`, "no gesture"},
		{"dialog cannot bind", `{"id":"d","type":"dialog","bind":"d"}`, "cannot bind"},
		{"divider spacing over 12", `{"id":"v","type":"divider","spacing":13}`, "0 to 12"},
		{"divider spacing not whole", `{"id":"v","type":"divider","spacing":1.5}`, "0 to 12"},
		{"spacer size negative", `{"id":"v","type":"spacer","size":-1}`, "0 to 12"},
		{"spacer size a string", `{"id":"v","type":"spacer","size":"4"}`, "0 to 12"},
		{"divider has no children", `{"id":"v","type":"divider","children":[{"id":"x","type":"text"}]}`, "has no children"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseNode([]byte(c.raw))
			wantInvalid(t, err, c.want)
		})
	}
}

func TestParseNode_TakesLayoutNodesWithinTheirRules(t *testing.T) {
	for _, raw := range []string{
		`{"id":"t","type":"tabs","label":"Views","selected":11,"children":` + panels(12) + `,"on":{"change":{"event":"tab","wake":true}}}`,
		`{"id":"t","type":"tabs"}`,
		`{"id":"t","type":"tabs","selected":0}`,
		`{"id":"s","type":"section","title":"More","open":true,"children":[{"id":"x","type":"text","text":"x"}]}`,
		`{"id":"d","type":"dialog","title":"Sure?","open":false,"children":[{"id":"x","type":"text"}],"on":{"dismiss":{"event":"closed"}}}`,
		`{"id":"d","type":"dialog"}`,
		`{"id":"v","type":"divider","spacing":0}`,
		`{"id":"v","type":"divider"}`,
		`{"id":"v","type":"spacer","size":12}`,
	} {
		if _, err := ParseNode([]byte(raw)); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

// layout is a screen with tabs, a section and a dialog whose dismiss is
// declared once with a then and once without.
const layout = `{"id":"s1","type":"screen","children":[
  {"id":"views","type":"tabs","label":"Views","selected":1,"on":{"change":{"event":"tab"}},"children":[
    {"id":"list","type":"text","label":"List","text":"l"},
    {"id":"map","type":"text","label":"Map","text":"m"},
    {"id":"chart","type":"text","label":"Chart","text":"c"}]},
  {"id":"more","type":"section","title":"More","children":[{"id":"x","type":"text","text":"x"}]},
  {"id":"ask","type":"dialog","title":"Sure?","open":true,"on":{"dismiss":{"event":"ask_closed","wake":true}},"children":[{"id":"q","type":"text","text":"q"}]},
  {"id":"note","type":"dialog","open":true,"on":{"dismiss":{"event":"note_closed","then":[{"op":"update","id":"status","props":{"text":"dismissed"}}]}}},
  {"id":"self","type":"dialog","open":true,"on":{"dismiss":{"event":"self_closed","then":[{"op":"update","id":"self","props":{"open":false,"title":"bye"}}]}}},
  {"id":"stale","type":"dialog","open":true,"on":{"dismiss":{"event":"stale_closed","then":[{"op":"remove","id":"gone"}]}}},
  {"id":"status","type":"text","text":"open"}
]}`

func TestCheckMessage_TabsSendThePanelIndex(t *testing.T) {
	tr := rendered(t, layout)
	ev := func(node, name, rest string) error {
		// ask's dismiss wakes the agent, so it goes on events.
		channel := ChannelInput
		if node == "ask" {
			channel = ChannelEvents
		}
		return CheckMessage(tr, channel, []byte(`{"fluid":1,"kind":"event","rev":1,"node":"`+node+`","name":"`+name+`"`+rest+`}`))
	}
	for _, ok := range []error{ev("views", "tab", `,"value":0`), ev("views", "tab", `,"value":2`), ev("ask", "ask_closed", ``), ev("ask", "ask_closed", `,"value":null`)} {
		if ok != nil {
			t.Errorf("refused: %v", ok)
		}
	}
	wantInvalid(t, ev("views", "tab", `,"value":3`), "index of one of its 3 panels")
	wantInvalid(t, ev("views", "tab", `,"value":-1`), "index of one")
	wantInvalid(t, ev("views", "tab", `,"value":1.5`), "index of one")
	wantInvalid(t, ev("views", "tab", `,"value":"1"`), "index of one")
	wantInvalid(t, ev("views", "tab", ``), "index of one")
	wantInvalid(t, ev("ask", "ask_closed", `,"value":true`), "sends no value")
	// The labels are the tree's: the tabs' own, and the chosen panel's.
	if l, vl := EventLabels(tr, "views", json.RawMessage(`2`)); l != "Views" || vl != "Chart" {
		t.Errorf("labels = %q, %q; want Views, Chart", l, vl)
	}
	if _, vl := EventLabels(tr, "views", json.RawMessage(`7`)); vl != "" {
		t.Errorf("a value naming no panel labelled %q", vl)
	}
}

// D30 (Q7): a dialog the person dismissed is closed in the stored tree,
// by its then where the then closes it, else by the core.
func TestReact_ClosesTheDismissedDialogInTheStoredTree(t *testing.T) {
	tr := rendered(t, layout)
	open := func(tr Tree, id string) bool { return dialogOpen(FindNode(tr, id)) }
	text := func(tr Tree, id string) string { return string(FindNode(tr, id).Props["text"]) }
	if !HasReaction(tr, "ask", "ask_closed") {
		t.Error("a dismiss without a then has no reaction: the core would not close the dialog")
	}

	// No then: the core's close alone.
	next, reacted, err := React(tr, "ask", "ask_closed", Limits{})
	if err != nil || !reacted || open(next, "ask") || next.Rev != tr.Rev+1 {
		t.Fatalf("no then: reacted %v, err %v, open %v, rev %d", reacted, err, open(next, "ask"), next.Rev)
	}

	// A then that leaves the dialog open: the then, then the core's close,
	// in one revision.
	next, reacted, err = React(tr, "note", "note_closed", Limits{})
	if err != nil || !reacted || open(next, "note") || text(next, "status") != `"dismissed"` || next.Rev != tr.Rev+1 {
		t.Fatalf("then leaves it open: reacted %v, err %v, open %v, status %s, rev %d", reacted, err, open(next, "note"), text(next, "status"), next.Rev)
	}

	// A then that closes the dialog itself: only the then.
	next, reacted, err = React(tr, "self", "self_closed", Limits{})
	if err != nil || !reacted || open(next, "self") || string(FindNode(next, "self").Props["title"]) != `"bye"` {
		t.Fatalf("then closes it: reacted %v, err %v", reacted, err)
	}

	// A then that no longer applies is dropped; the close is still made.
	next, reacted, err = React(tr, "stale", "stale_closed", Limits{})
	if err != nil || !reacted || open(next, "stale") {
		t.Fatalf("stale then: reacted %v, err %v, open %v", reacted, err, open(next, "stale"))
	}

	// A dialog the stored tree already holds closed: nothing to do.
	closed, _, _ := React(tr, "ask", "ask_closed", Limits{})
	_, reacted, err = React(closed, "ask", "ask_closed", Limits{})
	if reacted || err != nil {
		t.Errorf("an already closed dialog: reacted %v, err %v", reacted, err)
	}

	// A dialog removed by its own then is not closed after it.
	gone := rendered(t, `{"id":"s1","type":"screen","children":[{"id":"d","type":"dialog","open":true,
	  "on":{"dismiss":{"event":"d","then":[{"op":"remove","id":"d"}]}}}]}`)
	next, reacted, err = React(gone, "d", "d", Limits{})
	if err != nil || !reacted || FindNode(next, "d") != nil {
		t.Errorf("a then removing the dialog: reacted %v, err %v", reacted, err)
	}
}

// A patch that leaves a tabs selecting a panel it no longer has is
// refused whole, whether it moves selected or removes the panel; one that
// moves both together is taken.
func TestApply_HoldsTabsSelectedToItsPanels(t *testing.T) {
	tr := rendered(t, layout)
	if _, err := patch(t, tr, `[{"op":"update","id":"views","props":{"selected":2}}]`); err != nil {
		t.Errorf("selecting a panel it has: %v", err)
	}
	if _, err := patch(t, tr, `[{"op":"update","id":"views","props":{"selected":3}}]`); err == nil {
		t.Error("selecting past its panels was taken")
	}
	if _, err := patch(t, tr, `[{"op":"remove","id":"map"},{"op":"remove","id":"chart"}]`); err == nil {
		t.Error("removing the selected panel was taken")
	}
	if _, err := patch(t, tr, `[{"op":"update","id":"views","props":{"selected":0}},{"op":"remove","id":"chart"},{"op":"remove","id":"map"}]`); err != nil {
		t.Errorf("moving selected and removing panels together: %v", err)
	}
	if _, err := patch(t, tr, `[{"op":"insert","parent":"views","node":{"id":"n","type":"text","text":"no label"}}]`); err == nil {
		t.Error("a panel with no label was inserted")
	}
}

func TestSnapshotTapPart_ReachesALayoutNodeByItsPart(t *testing.T) {
	tr := rendered(t, layout)
	cases := []struct {
		id, node, part string
		index          int
		ok             bool
	}{
		{"chart", "views", "tab", 2, true},
		{"list", "views", "tab", 0, true},
		{"more", "more", "summary", 0, true},
		{"ask", "ask", "close", 0, true},
		{"views", "", "", 0, false},
		{"x", "", "", 0, false},
		{"nowhere", "", "", 0, false},
	}
	for _, c := range cases {
		node, part, index, ok := SnapshotTapPart(tr, c.id)
		if node != c.node || part != c.part || index != c.index || ok != c.ok {
			t.Errorf("%s: %q %q %d %v, want %q %q %d %v", c.id, node, part, index, ok, c.node, c.part, c.index, c.ok)
		}
	}
}
