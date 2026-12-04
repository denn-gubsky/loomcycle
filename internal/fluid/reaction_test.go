package fluid

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// prepared is "Who am I?" with each answer's next screen prepared: a press
// of yes replaces the question and shows a thinking line, a press of no
// removes the picture. Neither waits for the agent.
const prepared = `{"id":"screen-1","type":"screen","children":[
  {"id":"q","type":"heading","text":"Does it live in water?"},
  {"id":"picture","type":"image","emoji":"🐟"},
  {"id":"answer-yes","type":"choice","label":"Yes","value":true,"on":{"press":{"event":"choose","wake":true,"then":[
    {"op":"update","id":"q","props":{"text":"Does it have fins?"}},
    {"op":"insert","parent":"screen-1","node":{"id":"wait","type":"thinking","text":"Hmm..."}}]}}},
  {"id":"answer-no","type":"choice","label":"No","value":false,"on":{"press":{"event":"choose","wake":true,"then":[
    {"op":"remove","id":"picture"}]}}},
  {"id":"plain","type":"button","label":"Skip","on":{"press":{"event":"skip"}}}
]}`

func TestReact_AppliesTheEventsPreparedPatch(t *testing.T) {
	tr := rendered(t, prepared)
	next, reacted, err := React(tr, "answer-yes", "choose", Limits{})
	if err != nil || !reacted {
		t.Fatalf("React: %v, %v", reacted, err)
	}
	if next.Rev != tr.Rev+1 {
		t.Errorf("rev %d, want %d", next.Rev, tr.Rev+1)
	}
	q, _ := find(next.Root, "q")
	if string(q.Props["text"]) != `"Does it have fins?"` {
		t.Errorf("q text %s", q.Props["text"])
	}
	if w, _ := find(next.Root, "wait"); w == nil {
		t.Error("the thinking node was not inserted")
	}
	// The tree reacted to is untouched.
	if w, _ := find(tr.Root, "wait"); w != nil {
		t.Error("React changed the tree it was given")
	}
}

func TestReact_WithoutThenLeavesTheTree(t *testing.T) {
	tr := rendered(t, prepared)
	next, reacted, err := React(tr, "plain", "skip", Limits{})
	if err != nil || reacted || next.Rev != tr.Rev {
		t.Fatalf("React: %v, %v, rev %d", reacted, err, next.Rev)
	}
}

// A then that no longer applies is skipped with why: here the agent removed
// the picture the reaction removes, and then inserted a node whose id the
// other reaction inserts.
func TestReact_SkipsAThenThatNoLongerApplies(t *testing.T) {
	tr := rendered(t, prepared)
	moved, err := patch(t, tr, `[{"op":"remove","id":"picture"},
	  {"op":"insert","parent":"screen-1","node":{"id":"wait","type":"text","text":"taken"}}]`)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ node, want string }{{"answer-no", `no node "picture"`}, {"answer-yes", `"wait" is used twice`}} {
		next, reacted, err := React(moved, c.node, "choose", Limits{})
		if reacted || next.Rev != moved.Rev {
			t.Errorf("%s: reacted on a moved tree", c.node)
		}
		wantInvalid(t, err, c.want)
	}
	if _, _, err := React(moved, "gone", "choose", Limits{}); !errors.Is(err, ErrNoNode) {
		t.Errorf("a node the tree lacks: %v", err)
	}
	// A reaction is held to the tree's bounds like any patch.
	if _, reacted, err := React(tr, "answer-yes", "choose", Limits{MaxNodes: 6}); reacted || err == nil {
		t.Errorf("over the node bound: %v, %v", reacted, err)
	}
}

// A then is checked when the agent sends the tree, as a patch is, as far as
// it can be before it meets the tree it will change.
func TestParseNode_ChecksAThenAsAPatch(t *testing.T) {
	choice := func(then string) string {
		return `{"id":"c","type":"choice","value":1,"on":{"press":{"event":"go","then":` + then + `}}}`
	}
	cases := []struct{ name, raw, want string }{
		{"empty", choice(`[]`), "then is 1 to"},
		{"not ops", choice(`{"op":"remove"}`), "on \"press\""},
		{"unknown op", choice(`[{"op":"move","id":"x"}]`), "op must be"},
		{"unknown key", choice(`[{"op":"remove","id":"x","why":1}]`), "must be {op"},
		{"remove takes no node", choice(`[{"op":"remove","id":"x","node":{"id":"y","type":"text"}}]`), "remove takes no node"},
		{"bad id", choice(`[{"op":"remove","id":"a b"}]`), `id "a b"`},
		{"replace needs a node", choice(`[{"op":"replace","id":"x"}]`), "replace needs a node"},
		{"insert needs a parent", choice(`[{"op":"insert","node":{"id":"y","type":"text"}}]`), `parent ""`},
		{"negative index", choice(`[{"op":"insert","parent":"p","index":-1,"node":{"id":"y","type":"text"}}]`), "index"},
		{"update needs props", choice(`[{"op":"update","id":"x"}]`), "update needs props"},
		{"update type", choice(`[{"op":"update","id":"x","props":{"type":"text"}}]`), "cannot change type"},
		{"update bad on", choice(`[{"op":"update","id":"x","props":{"on":{"press":{"event":"Bad"}}}}]`), "event name"},
		{"catalog", choice(`[{"op":"replace","id":"x","node":{"id":"y","type":"marquee"}}]`), `unknown type "marquee"`},
		{"x- types", choice(`[{"op":"replace","id":"x","node":{"id":"y","type":"x-dial"}}]`), "unknown type"},
		{"ids in one node", choice(`[{"op":"replace","id":"x","node":{"id":"y","type":"stack","children":[{"id":"y","type":"text"}]}}]`), "used twice"},
		{"unknown on key", `{"id":"c","type":"choice","value":1,"on":{"press":{"event":"go","when":"now"}}}`, "must be {event"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseNode([]byte(c.raw))
			wantInvalid(t, err, c.want)
		})
	}
	// Ids a then inserts need not be free when the tree is sent: that is
	// known only when it is applied.
	mustNode(t, `{"id":"s","type":"stack","children":[`+choice(`[{"op":"insert","parent":"s","node":{"id":"c","type":"text"}}]`)+`]}`)
}

// A chain of reactions nests no deeper than a tree may.
func TestParseNode_BoundsTheDepthOfNestedReactions(t *testing.T) {
	node := `{"id":"leaf","type":"button"}`
	for i := 0; i < MaxDepth+1; i++ {
		node = `{"id":"b` + string(rune('a'+i%26)) + `","type":"button","on":{"press":{"event":"go","then":[{"op":"replace","id":"x","node":` + node + `}]}}}`
	}
	_, err := ParseNode([]byte(node))
	wantInvalid(t, err, "deeper than")
}

// A then is part of the tree: it round-trips through the store and counts
// toward the tree's bytes.
func TestReact_ThenRoundTripsAndCountsTowardTheTreeBytes(t *testing.T) {
	tr := rendered(t, prepared)
	b, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseTree(b)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := find(back.Root, "answer-yes")
	if h := n.On["press"]; len(h.Then) != 2 || h.Then[1].Node == nil || h.Then[1].Node.ID != "wait" {
		t.Fatalf("then after a round trip: %+v", h)
	}
	big := `[{"op":"update","id":"q","props":{"text":"` + strings.Repeat("a", 2000) + `"}}]`
	root := mustNode(t, `{"id":"s","type":"stack","children":[{"id":"c","type":"button","on":{"press":{"event":"go","then":`+big+`}}}]}`)
	wantInvalid(t, Validate(root, Limits{MaxTreeBytes: 1000}), "bytes")
}
