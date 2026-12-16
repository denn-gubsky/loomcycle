package fluid

import (
	"strings"
	"testing"
	"time"
)

// A then that inserts under a hidden node, or sets a visible_to, is not in
// the copy of someone the node is hidden from.
func TestVisibleTree_DropsAThenIntoAHiddenParentOrSettingVisibleTo(t *testing.T) {
	tr := mustTree(t, `{"rev":1,"root":{"id":"s","type":"screen","children":[
	  {"id":"box","type":"stack","visible_to":["owner"]},
	  {"id":"b1","type":"button","label":"a","on":{"press":{"event":"a","then":[{"op":"insert","parent":"box","node":{"id":"n","type":"text","text":"y"}}]}}},
	  {"id":"b2","type":"button","label":"b","on":{"press":{"event":"b","then":[{"op":"update","id":"b2","props":{"visible_to":["owner"]}}]}}}]}}`)
	v := VisibleTree(tr, Viewer{Subject: "bob", Role: RoleParticipant})
	for _, id := range []string{"b1", "b2"} {
		if len(FindNode(v, id).On["press"].Then) > 0 {
			t.Errorf("%s keeps a then that names a hidden node or sets visible_to", id)
		}
	}
}

// An exclusive gesture's node holds no visible_to below it: a change to
// what some cannot see would refuse their gesture, and so tell them of it.
func TestValidate_ExclusiveOverHiddenContentRefused(t *testing.T) {
	root, err := ParseNode([]byte(`{"id":"s","type":"screen","children":[{"id":"f","type":"form","on":{"submit":{"event":"go","exclusive":true}},"children":[
	  {"id":"t","type":"text","text":"x","visible_to":["owner"]}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(root, Limits{}); err == nil || !strings.Contains(err.Error(), "exclusive") {
		t.Fatalf("exclusive over a hidden descendant: %v", err)
	}
	self, err := ParseNode([]byte(`{"id":"s","type":"screen","children":[{"id":"b","type":"button","label":"x","visible_to":["owner"],"on":{"press":{"event":"go","exclusive":true}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(self, Limits{}); err != nil {
		t.Fatalf("an exclusive node hidden itself: %v", err)
	}
}

// Unclaim takes back only the subject's own claim, one revision up.
func TestUnclaim_OnlyTheClaimersOneRevisionUp(t *testing.T) {
	claimed, err := Claim(mustTree(t, guardedTree), "go", "bob", time.Unix(0, 0), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Unclaim(claimed, "go", "dave"); err == nil {
		t.Fatal("dave took back bob's claim")
	}
	back, err := Unclaim(claimed, "go", "bob")
	if err != nil || ClaimedBy(back, "go") != "" || back.Rev != claimed.Rev+1 {
		t.Fatalf("unclaim: %v, by %q at %d", err, ClaimedBy(back, "go"), back.Rev)
	}
}
