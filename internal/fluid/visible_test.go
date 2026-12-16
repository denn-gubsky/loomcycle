package fluid

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func mustTree(t *testing.T, raw string) Tree {
	t.Helper()
	tr, err := ParseTree([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestVisibleTo_RefusesWhatNamesNoOne(t *testing.T) {
	for _, v := range []string{`[]`, `"owner"`, `["everyone"]`, `["user:"]`, `["user:a b"]`, `["group:*"]`, `["owner","owner"]`, `["team:x"]`} {
		raw := `{"id":"n","type":"text","text":"x","visible_to":` + v + `}`
		if _, err := ParseNode([]byte(raw)); err == nil {
			t.Errorf("visible_to %s was taken", v)
		}
	}
	if _, err := ParseNode([]byte(`{"id":"n","type":"text","text":"x","visible_to":["owner","participants","viewers","user:bob@x.io","group:proj-1"]}`)); err != nil {
		t.Fatalf("a valid visible_to: %v", err)
	}
}

// A tabs' panel takes no visible_to: a person's tabs would count other
// panels than the agent's, and an index would name another panel.
func TestVisibleTo_TabsPanelRefused(t *testing.T) {
	root, err := ParseNode([]byte(`{"id":"s","type":"screen","children":[{"id":"tb","type":"tabs","children":[
	  {"id":"p1","type":"stack","label":"One"},{"id":"p2","type":"stack","label":"Two","visible_to":["owner"]}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(root, Limits{}); err == nil || !strings.Contains(err.Error(), "panel") {
		t.Fatalf("a hidden panel: %v", err)
	}
}

func TestVisibleTree_FiltersPerPerson(t *testing.T) {
	tr := mustTree(t, `{"rev":2,"root":{"id":"s","type":"screen","children":[
	  {"id":"a","type":"text","text":"all"},
	  {"id":"o","type":"card","visible_to":["owner"],"children":[{"id":"o1","type":"text","text":"x"}]},
	  {"id":"p","type":"text","text":"p","visible_to":["participants","user:carol"]},
	  {"id":"g","type":"text","text":"g","visible_to":["group:proj"]}]}}`)
	ids := func(v Viewer) string { return strings.Join(NodeIDs(VisibleTree(tr, v)), ",") }
	for _, c := range []struct {
		v    Viewer
		want string
	}{
		{Viewer{Subject: "alice", Role: RoleOwner}, "s,a,o,o1"},
		{Viewer{Subject: "bob", Role: RoleParticipant}, "s,a,p"},
		{Viewer{Subject: "carol", Role: RoleViewer}, "s,a,p"},
		{Viewer{Subject: "erin", Role: RoleViewer, Groups: []string{"proj"}}, "s,a,g"},
	} {
		if got := ids(c.v); got != c.want {
			t.Errorf("%s sees %s; want %s", c.v.Subject, got, c.want)
		}
	}
	if NodeIDs(tr)[2] != "o" {
		t.Fatal("VisibleTree changed the tree it filtered")
	}
	hiddenRoot := mustTree(t, `{"rev":1,"root":{"id":"s","type":"screen","visible_to":["owner"]}}`)
	if v := VisibleTree(hiddenRoot, Viewer{Subject: "bob", Role: RoleParticipant}); v.Root != nil || v.Rev != 1 {
		t.Fatalf("a hidden root: %+v", v)
	}
}

// A person's view carries no id of a node hidden from them anywhere, the
// per-node revisions included.
func TestVisibleTree_NodeRevNamesNoHiddenNode(t *testing.T) {
	tr := mustTree(t, `{"rev":3,"node_rev":{"pub":2,"secret":3},"root":{"id":"s","type":"screen","children":[
	  {"id":"pub","type":"button","label":"a","on":{"press":{"event":"a","exclusive":true}}},
	  {"id":"secret","type":"button","label":"b","visible_to":["owner"],"on":{"press":{"event":"b","exclusive":true}}}]}}`)
	v := VisibleTree(tr, Viewer{Subject: "bob", Role: RoleParticipant})
	b := string(mustJSON(t, v))
	if strings.Contains(b, "secret") {
		t.Fatalf("bob's view names the hidden node: %s", b)
	}
	if v.NodeRev["pub"] != 2 {
		t.Fatalf("bob's view lost a node he sees from node_rev: %v", v.NodeRev)
	}
	if tr.NodeRev["secret"] != 3 {
		t.Fatal("VisibleTree changed the stored node_rev")
	}
}

func TestOnePerson_SingleSubjectOnly(t *testing.T) {
	tr := mustTree(t, `{"rev":1,"root":{"id":"s","type":"screen","children":[
	  {"id":"d1","type":"dialog","open":true,"visible_to":["user:bob"]},
	  {"id":"d2","type":"dialog","open":true,"visible_to":["participants"]},
	  {"id":"c","type":"card","visible_to":["owner"],"children":[{"id":"d3","type":"dialog","open":true}]},
	  {"id":"d4","type":"dialog","open":true}]}}`)
	for id, want := range map[string]bool{"d1": true, "d2": false, "d3": true, "d4": false} {
		if _, ok := OnePerson(tr, id); ok != want {
			t.Errorf("%s: one person %v; want %v", id, ok, want)
		}
	}
}

const guardedTree = `{"rev":1,"root":{"id":"s","type":"screen","children":[
  {"id":"go","type":"button","label":"Go","on":{"press":{"event":"go","exclusive":true,"claim":true}}},
  {"id":"other","type":"text","text":"x"}]}}`

// node_rev moves when a node with an exclusive entry changes, stays when
// something else does or the agent re-renders it as it was, and a claim
// moves the tree's revision but not node_rev.
func TestNodeRev_MovesOnlyWithTheNode(t *testing.T) {
	render := func(tree string, prev Tree) Tree {
		t.Helper()
		c, err := ParseCommand([]byte(`{"fluid":1,"kind":"render","tree":` + tree + `}`))
		if err != nil {
			t.Fatal(err)
		}
		next, err := Apply(prev, c, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	root := string(mustJSON(t, mustTree(t, guardedTree).Root))
	t1 := render(root, Tree{})
	if t1.NodeRev["go"] != 1 || len(t1.NodeRev) != 1 {
		t.Fatalf("first render node_rev = %v", t1.NodeRev)
	}
	t2 := render(strings.Replace(root, `"text":"x"`, `"text":"y"`, 1), t1)
	if t2.NodeRev["go"] != 1 || t2.Rev != 2 {
		t.Fatalf("another node changed: node_rev = %v at %d", t2.NodeRev, t2.Rev)
	}
	t3 := render(strings.Replace(root, `"label":"Go"`, `"label":"Go v2"`, 1), t2)
	if t3.NodeRev["go"] != 3 {
		t.Fatalf("the node changed: node_rev = %v", t3.NodeRev)
	}
	claimed, err := Claim(t3, "go", "bob", time.Unix(0, 0), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Rev != 4 || claimed.NodeRev["go"] != 3 || ClaimedBy(claimed, "go") != "bob" {
		t.Fatalf("after a claim: rev %d node_rev %v by %q", claimed.Rev, claimed.NodeRev, ClaimedBy(claimed, "go"))
	}
	if NodeChangedSince(claimed, "go", 3) || !NodeChangedSince(claimed, "go", 2) {
		t.Fatal("NodeChangedSince does not read node_rev")
	}
	if _, err := Claim(claimed, "go", "dave", time.Unix(0, 0), Limits{}); !errors.Is(err, ErrClaimed) {
		t.Fatalf("a second claim: %v", err)
	}
}

// The claim's props are the core's: what the agent sends never carries
// one, and a command that changes or re-renders the node releases it.
func TestClaim_ReleasedByTheAgentsChangeNeverSetByIt(t *testing.T) {
	base := mustTree(t, guardedTree)
	base.NodeRev = map[string]int{"go": 1}
	claimed, err := Claim(base, "go", "bob", time.Unix(0, 0), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	patch := func(ops string) Tree {
		t.Helper()
		c, err := ParseCommand([]byte(`{"fluid":1,"kind":"patch","ops":` + ops + `}`))
		if err != nil {
			t.Fatal(err)
		}
		next, err := Apply(claimed, c, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	if got := patch(`[{"op":"update","id":"other","props":{"text":"z"}}]`); ClaimedBy(got, "go") != "bob" {
		t.Fatal("a patch of another node released the claim")
	}
	if got := patch(`[{"op":"update","id":"go","props":{"label":"Go!"}}]`); ClaimedBy(got, "go") != "" {
		t.Fatal("an update of the node kept its claim")
	}
	if got := patch(`[{"op":"update","id":"other","props":{"claimed_by":"mallory"}}]`); ClaimedBy(got, "other") != "" {
		t.Fatal("an update set claimed_by")
	}
	if got := patch(`[{"op":"insert","parent":"s","node":{"id":"n","type":"text","text":"x","claimed_by":"mallory"}}]`); ClaimedBy(got, "n") != "" {
		t.Fatal("an inserted node carried claimed_by")
	}
	c, err := ParseCommand([]byte(`{"fluid":1,"kind":"render","tree":{"id":"s","type":"screen","children":[{"id":"go","type":"button","label":"Go","claimed_by":"bob","on":{"press":{"event":"go","claim":true}}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if next, err := Apply(claimed, c, Limits{}); err != nil || ClaimedBy(next, "go") != "" {
		t.Fatalf("a render kept or set a claim: %v", err)
	}
}

// A custom component's events are the component's: no exclusive, no claim.
func TestGuards_RefusedOnACustomComponent(t *testing.T) {
	for _, g := range []string{`"exclusive":true`, `"claim":true`} {
		if _, err := ParseNode([]byte(`{"id":"x","type":"x-board","on":{"pick":{"event":"pick",` + g + `}}}`)); err == nil {
			t.Errorf("a component's entry took %s", g)
		}
	}
	if g := EventGuards(mustTree(t, guardedTree), "go", "go"); !g.Exclusive || !g.Claim {
		t.Fatalf("guards = %+v", g)
	}
}

// seen_rev is held to the revisions the surface has had: one above the
// stored revision is taken as it, never refused, and no refusal names it.
func TestCheckMessage_SeenRevBounded(t *testing.T) {
	tr := mustTree(t, guardedTree)
	tr.Rev = 4
	for seen, want := range map[int]int{0: 0, 4: 4, 5: 4, 999: 4, -1: -1} {
		_, body, err := EventMessageSeen(tr, "go", "go", nil, "", &seen)
		switch {
		case want < 0:
			if err == nil || strings.Contains(err.Error(), "4") {
				t.Errorf("seen_rev %d: %v; want a refusal naming no revision", seen, err)
			}
		case err != nil || !strings.Contains(string(body), `"seen_rev":`+strconv.Itoa(want)):
			t.Errorf("seen_rev %d: %s, %v; want seen_rev %d", seen, body, err, want)
		}
	}
}

// A then that names a node hidden from the person, or carries visible_to,
// is not in their copy; the tree's own keeps it.
func TestVisibleTree_DropsAThenThatWouldShowAHiddenNode(t *testing.T) {
	tr := mustTree(t, `{"rev":1,"root":{"id":"s","type":"screen","children":[
	  {"id":"h","type":"text","text":"x","visible_to":["owner"]},
	  {"id":"b1","type":"button","label":"a","on":{"press":{"event":"a","then":[{"op":"remove","id":"h"}]}}},
	  {"id":"b2","type":"button","label":"b","on":{"press":{"event":"b","then":[{"op":"insert","parent":"s","node":{"id":"n","type":"text","text":"y","visible_to":["owner"]}}]}}},
	  {"id":"b3","type":"button","label":"c","on":{"press":{"event":"c","then":[{"op":"update","id":"b1","props":{"label":"z"}}]}}}]}}`)
	v := VisibleTree(tr, Viewer{Subject: "bob", Role: RoleParticipant})
	for id, keeps := range map[string]bool{"b1": false, "b2": false, "b3": true} {
		if got := len(FindNode(v, id).On["press"].Then) > 0; got != keeps {
			t.Errorf("%s keeps its then: %v; want %v", id, got, keeps)
		}
	}
	if len(FindNode(tr, "b1").On["press"].Then) == 0 {
		t.Fatal("the stored tree lost its then")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
