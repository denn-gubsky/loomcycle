package fluid

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const pulse = `[{"motion":"t","attention":"pulse"}]`

// effectTree is a screen of a text "t" and nodes.
func effectTree(nodes string) string {
	return `{"id":"s","type":"screen","children":[{"id":"t","type":"text","text":"T"},` + nodes + `]}`
}

func applyRaw(t *testing.T, tr Tree, body string) (Tree, error) {
	t.Helper()
	c, err := ParseCommand([]byte(body))
	if err != nil {
		return tr, err
	}
	return Apply(tr, c, Limits{})
}

func renderRaw(t *testing.T, tree string) (Tree, error) {
	t.Helper()
	return applyRaw(t, Tree{}, `{"fluid":1,"kind":"render","tree":`+tree+`}`)
}

func wantRefusal(t *testing.T, what string, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Errorf("%s: %v", what, err)
	case want != "" && (err == nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want)):
		t.Errorf("%s: got %v, want a refusal saying %q", what, err, want)
	}
}

func TestEffects_AListIsHeldToItsShapeAndItsTargets(t *testing.T) {
	item := `{"motion":"t","attention":"pulse"}`
	for effects, want := range map[string]string{
		pulse: "",
		`[{"motion":"b","attention":"glow","delay_ms":5000}]`: "",
		`[` + strings.Repeat(item+",", 7) + item + `]`:        "",
		`[` + strings.Repeat(item+",", 8) + item + `]`:        "1 to 8",
		`[]`: "1 to 8",
		`{}`: "1 to 8",
		`[{"motion":"gone","attention":"pulse"}]`:                `names node "gone"`,
		`[{"motion":"t"}]`:                                       "attention must be one of",
		`[{"motion":"t","attention":"spin"}]`:                    "attention must be one of",
		`[{"attention":"pulse"}]`:                                "motion is the id",
		`[{"motion":"t","attention":"pulse","delay_ms":5001}]`:   "delay_ms",
		`[{"motion":"t","attention":"pulse","delay_ms":-1}]`:     "delay_ms",
		`[{"motion":"t","attention":"pulse","url":"https://x"}]`: "unknown field",
		`[{"lottie":"t"}]`:                                       "as a lottie, and it is a text",
		`[{"Motion":"t","attention":"pulse"}]`:                   "unknown field",
		`[7]`:                                                    "effect 0 must be",
	} {
		_, err := renderRaw(t, effectTree(`{"id":"b","type":"button","text":"Go","on":{"press":{"event":"go","effects":`+effects+`}}}`))
		wantRefusal(t, "press "+effects, err, want)
		_, err = renderRaw(t, effectTree(`{"id":"b","type":"text","when":[{"path":"/x","on":"change","effects":`+effects+`}]}`))
		wantRefusal(t, "when "+effects, err, want)
	}
	_, err := renderRaw(t, effectTree(`{"id":"b","type":"x-dial","on":{"turn":{"event":"go","effects":`+pulse+`}}}`))
	wantRefusal(t, "a component's event", err, "carry no effects")
}

func TestEffects_AWhenIsHeldToItsShape(t *testing.T) {
	entry := func(path, on, more string) string {
		return fmt.Sprintf(`{"path":%q,"on":%q,"effects":%s%s}`, path, on, pulse, more)
	}
	for when, want := range map[string]string{
		`[` + entry("/a/b", "rise", "") + `,` + entry("/a", "fall", "") + `]`: "",
		`[` + entry("/a", "equals", `,"value":"won"`) + `]`:                   "",
		`[` + entry("/a", "equals", `,"value":false`) + `]`:                   "",
		`null`: "",
		`[` + entry("/a", "rise", "") + `,` + entry("/a", "fall", "") + `,` + entry("/a", "change", "") + `]`: "1 to 2",
		`"soon"`:                              "1 to 2",
		`[]`:                                  "1 to 2",
		`[` + entry("a", "rise", "") + `]`:    "JSON Pointer",
		`[` + entry("/a~2", "rise", "") + `]`: "path",
		`[` + entry("/a", "grows", "") + `]`:  "on must be one of",
		`[` + entry("/a", "equals", "") + `]`: "equals needs a value",
		`[` + entry("/a", "equals", `,"value":[1]`) + `]`:     "equals needs a value",
		`[` + entry("/a", "rise", `,"value":1`) + `]`:         "only equals takes a value",
		`[{"path":"/a","on":"rise"}]`:                         "1 to 8",
		`[{"Path":"/a","ON":"rise","effects":` + pulse + `}]`: "unknown field",
		`[` + entry("/a", "rise", `,"every":1`) + `]`:         "unknown field",
	} {
		_, err := renderRaw(t, effectTree(`{"id":"n","type":"stat","label":"L","value":1,"when":`+when+`}`))
		wantRefusal(t, when, err, want)
	}
	if _, err := renderRaw(t, effectTree(`{"id":"n","type":"x-dial","when":"soon"}`)); err != nil {
		t.Errorf("a component's when is its own prop: %v", err)
	}
	var many []string
	for i := range MaxTreeTriggers + 1 {
		many = append(many, fmt.Sprintf(`{"id":"n%d","type":"text","when":[%s]}`, i, entry("/a", "rise", "")))
	}
	_, err := renderRaw(t, effectTree(strings.Join(many[1:], ",")))
	wantRefusal(t, "16 entries", err, "")
	_, err = renderRaw(t, effectTree(strings.Join(many, ",")))
	wantRefusal(t, "17 entries", err, "over 16")
}

// A tree stored with another value under "when" still reads, and the value
// stops no write of anything else.
func TestEffects_AnOlderWhenStopsNoOtherWrite(t *testing.T) {
	root, err := ParseNode([]byte(`{"id":"s","type":"screen","children":[{"id":"n","type":"text","when":"soon"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	tr := Tree{Rev: 1, Root: root}
	if _, err := applyRaw(t, tr, `{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"n","props":{"text":"N"}}]}`); err != nil {
		t.Error(err)
	}
	_, err = applyRaw(t, tr, `{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"n","props":{"when":"later"}}]}`)
	wantRefusal(t, "a when the patch writes", err, "1 to 2")
}

func TestEffects_AreCheckedInAPreparedReaction(t *testing.T) {
	for op, want := range map[string]string{
		`{"op":"insert","parent":"s","node":{"id":"new","type":"text","when":"soon"}}`:                                   "1 to 2",
		`{"op":"update","id":"t","props":{"when":"soon"}}`:                                                               "1 to 2",
		`{"op":"update","id":"b","props":{"on":{"press":{"event":"go","effects":[{"motion":"t","attention":"spin"}]}}}}`: "attention must be one of",
	} {
		_, err := renderRaw(t, effectTree(`{"id":"b","type":"button","text":"Go","on":{"press":{"event":"go","then":[`+op+`]}}}`))
		wantRefusal(t, op, err, want)
	}
}

// A press that takes a target away must refuse neither itself nor what the
// agent sends next.
func TestEffects_AReactionMayTakeATargetAway(t *testing.T) {
	tr, err := renderRaw(t, effectTree(`{"id":"b","type":"button","text":"Go","on":{"press":{"event":"go","effects":`+pulse+`,"then":[{"op":"remove","id":"t"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	next, applied, err := React(tr, "b", "go", Limits{})
	if err != nil || !applied {
		t.Fatalf("the reaction: applied %v, %v", applied, err)
	}
	if len(FindNode(next, "b").On["press"].Effects) != 0 {
		t.Error("an effect outlives its node")
	}
	next, err = applyRaw(t, next, `{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"b","props":{"text":"Again"}}]}`)
	if err != nil {
		t.Fatalf("the agent's next patch: %v", err)
	}
	for _, op := range []string{
		`{"op":"update","id":"b","props":{"on":{"press":{"event":"go","effects":` + pulse + `}}}}`,
		`{"op":"update","id":"b","props":{"when":[{"path":"/a","on":"rise","effects":` + pulse + `}]}}`,
		`{"op":"insert","parent":"s","node":{"id":"c","type":"card","children":[{"id":"d","type":"button","text":"D","on":{"press":{"event":"go","effects":` + pulse + `}}}]}}`,
	} {
		_, err = applyRaw(t, next, `{"fluid":1,"kind":"patch","ops":[`+op+`]}`)
		wantRefusal(t, op, err, `names node "t"`)
	}
	// In one patch the order does not matter.
	if _, err = applyRaw(t, next, `{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"b","props":{"on":{"press":{"event":"go","effects":`+pulse+`}}}},{"op":"insert","parent":"s","node":{"id":"t","type":"text"}}]}`); err != nil {
		t.Errorf("a target the same patch inserts: %v", err)
	}
}

func TestEffects_AViewNamesNoHiddenTarget(t *testing.T) {
	tr, err := renderRaw(t, `{"id":"s","type":"screen","children":[
		{"id":"secret","type":"text","text":"S","visible_to":["owner"]},{"id":"t","type":"text","text":"T"},
		{"id":"b","type":"button","text":"Go","on":{"press":{"event":"go","effects":[{"motion":"secret","attention":"glow"},{"motion":"t","attention":"pulse"}]}},
		 "when":[{"path":"/a","on":"rise","effects":[{"motion":"secret","attention":"glow"}]},{"path":"/b","on":"fall","effects":[{"motion":"t","attention":"pulse"},{"motion":"secret","attention":"glow"}]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	view := VisibleTree(tr, Viewer{Subject: "other", Role: "participant"})
	viewRoot, _ := json.Marshal(view.Root)
	b, _ := json.Marshal(view)
	if strings.Contains(string(b), "secret") {
		t.Errorf("the view names the hidden node: %s", b)
	}
	if !strings.Contains(string(b), `"attention":"pulse"`) || !strings.Contains(string(b), `"/b"`) || strings.Contains(string(b), `"/a"`) {
		t.Errorf("the view keeps the effects it can show, and no more: %s", b)
	}
	// Nor once the node is gone, when the view hides nothing any more.
	gone, err := applyRaw(t, tr, `{"fluid":1,"kind":"patch","ops":[{"op":"remove","id":"secret"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if after, _ := json.Marshal(VisibleTree(gone, Viewer{Subject: "other", Role: "participant"}).Root); string(after) != string(viewRoot) {
		t.Errorf("the removal shows in the view:\n%s\nwas\n%s", after, viewRoot)
	}
	b, _ = json.Marshal(tr)
	if strings.Count(string(b), "secret") != 4 {
		t.Errorf("the stored tree changed: %s", b)
	}
}

// What a later op of the patch undoes is not checked, and a component's
// props are its own wherever they are written.
func TestEffects_OnlyWhatAPatchLeavesIsChecked(t *testing.T) {
	tr, err := renderRaw(t, effectTree(`{"id":"b","type":"button","text":"Go"},{"id":"d","type":"x-dial"}`))
	if err != nil {
		t.Fatal(err)
	}
	const lost = `{"on":{"press":{"event":"go","effects":[{"motion":"gone","attention":"pulse"}]}}}`
	for ops, want := range map[string]string{
		`{"op":"update","id":"b","props":` + lost + `}`:                                                                                                                                            `names node "gone"`,
		`{"op":"update","id":"b","props":` + lost + `},{"op":"update","id":"b","props":{"on":null}}`:                                                                                               "",
		`{"op":"update","id":"b","props":{"when":"x","motion":"x"}},{"op":"remove","id":"b"}`:                                                                                                      "",
		`{"op":"update","id":"d","props":{"when":"x","motion":"x"}},{"op":"remove","id":"d"}`:                                                                                                      "",
		`{"op":"update","id":"b","props":{"on":{"press":{"event":"go","then":[{"op":"insert","parent":"s","node":{"id":"d2","type":"x-dial"}},{"op":"update","id":"d2","props":{"when":"x"}}]}}}}`: "",
	} {
		_, err := applyRaw(t, tr, `{"fluid":1,"kind":"patch","ops":[`+ops+`]}`)
		wantRefusal(t, ops, err, want)
	}
}

// A person's press may take the tree over a bound; the agent's next patch
// is not refused for it unless it adds more.
func TestEffects_AReactionPastTheBoundStopsNoPatch(t *testing.T) {
	var adds []string
	for i := range MaxTreeTriggers + 4 {
		adds = append(adds, fmt.Sprintf(`{"op":"insert","parent":"s","node":{"id":"n%d","type":"text","motion":{"loop":"bob"},"when":[{"path":"/a","on":"rise","effects":%s}]}}`, i, pulse))
	}
	tr, err := renderRaw(t, effectTree(`{"id":"b","type":"button","text":"Go","on":{"press":{"event":"go","then":[`+strings.Join(adds, ",")+`]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	tr, applied, err := React(tr, "b", "go", Limits{})
	if err != nil || !applied {
		t.Fatalf("applied %v, %v", applied, err)
	}
	const entry = `"when":[{"path":"/b","on":"fall","effects":` + pulse + `}]`
	_, err = applyRaw(t, tr, `{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"n1","props":{`+entry+`,"motion":{"loop":"spin"}}}]}`)
	wantRefusal(t, "a changed entry", err, "")
	_, err = applyRaw(t, tr, `{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"t","props":{`+entry+`}}]}`)
	wantRefusal(t, "one more", err, "over 16")
}

func TestEffects_ShareIsForEffects(t *testing.T) {
	const b = `{"id":"b","type":"button","text":"Go","on":{"press":{"event":"go","share":true%s}}},{"id":"u","type":"text","visible_to":["owner"]}`
	_, err := renderRaw(t, effectTree(fmt.Sprintf(b, "")))
	wantRefusal(t, "share alone", err, "share is for effects")
	tr, err := renderRaw(t, effectTree(fmt.Sprintf(b, `,"effects":[{"motion":"u","attention":"pulse"}]`)))
	if err != nil {
		t.Fatal(err)
	}
	if len(SharedEffects(tr, "b", "go")) != 1 || SharedEffects(tr, "b", "other") != nil || SharedEffects(tr, "x", "go") != nil {
		t.Error("the shared effects are the entry's")
	}
	other := Viewer{Subject: "bob", Role: "participant"}
	if h := FindNode(VisibleTree(tr, other), "b").On["press"]; h.Share || len(h.Effects) != 0 {
		t.Errorf("a view keeps %+v", h)
	}
	if got := ShownEffects(tr, other, SharedEffects(tr, "b", "go")); len(got) > 0 {
		t.Error("bob does not see the target")
	}
	if !other.Among([]string{"owner", "user:bob"}) || other.Among([]string{"viewers"}) {
		t.Error("to names people as visible_to does")
	}
	if CheckAudience([]string{"bob"}) == nil || CheckAudience([]string{"group:team"}) != nil {
		t.Error("an audience is held to visible_to's names")
	}
}

// A when from before it was a prop is not read, so a view does not pass on
// what it may name.
func TestEffects_AViewDropsAWhenItCannotRead(t *testing.T) {
	tr, err := ParseTree([]byte(`{"rev":1,"root":{"id":"s","type":"screen","children":[
		{"id":"secret","type":"text","visible_to":["owner"]},
		{"id":"b","type":"text","text":"B","when":[{"Path":"/a","on":"rise","effects":[{"motion":"secret","attention":"pulse"}]}]}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(VisibleTree(tr, Viewer{Subject: "other", Role: "participant"}))
	if strings.Contains(string(b), "secret") || !strings.Contains(string(b), `"text":"B"`) {
		t.Errorf("the view = %s", b)
	}
	if b, _ := json.Marshal(tr); !strings.Contains(string(b), `"when"`) {
		t.Error("the stored tree changed")
	}
}
