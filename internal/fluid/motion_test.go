package fluid

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// motionSend is what the agent's own command answers.
func motionSend(t *testing.T, tr Tree, body string) (Tree, error) {
	t.Helper()
	c, err := ParseCommand([]byte(body))
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return Apply(tr, c, Limits{})
}

func motionTree(t *testing.T, nodes string) error {
	t.Helper()
	_, err := motionSend(t, Tree{}, `{"fluid":1,"kind":"render","tree":{"id":"s","type":"screen","children":[`+nodes+`]}}`)
	return err
}

func TestMotion_TakesOnlyItsOwnWords(t *testing.T) {
	for motion, want := range map[string]string{
		`{"enter":"rise","attention":"pulse","cue":3,"loop":"bob"}`: "",
		`{"enter":"none","loop":"none"}`:                            "",
		`{"attention":"glow","cue":"/score/home"}`:                  "",
		`{"attention":"shake","cue":"goal-2"}`:                      "",
		`{"attention":"shake","cue":false}`:                         "",
		`{}`:                                                        "",
		`null`:                                                      "",
		`"fade"`:                                                    "motion is an object",
		`["fade"]`:                                                  "motion is an object",
		`{"enter":"explode"}`:                                       "motion.enter must be one of fade",
		`{"enter":1}`:                                               "motion.enter must be one of fade",
		`{"loop":"spin 1s infinite"}`:                               "motion.loop must be one of spin",
		`{"keyframes":[]}`:                                          `motion has no "keyframes"`,
		`{"attention":"pulse"}`:                                     "give a cue",
		`{"attention":"pulse","cue":null}`:                          "give a cue",
		`{"attention":"pulse","cue":[1]}`:                           "motion.cue is",
		`{"attention":"pulse","cue":"/a~2"}`:                        "motion.cue",
		`{"attention":"pulse","cue":"` + strings.Repeat("x", 65) + `"}`: "motion.cue is",
	} {
		for _, typ := range []string{"text", "card", "image"} {
			err := motionTree(t, fmt.Sprintf(`{"id":"n","type":%q,"motion":%s}`, typ, motion))
			if want == "" && err != nil {
				t.Errorf("%s with motion %s: %v", typ, motion, err)
			}
			if want != "" && (err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), `"n"`)) {
				t.Errorf("%s with motion %s: got %v, want it to name the node and say %q", typ, motion, err, want)
			}
		}
	}
}

func TestMotion_IsAComponentsOwnProp(t *testing.T) {
	if err := motionTree(t, `{"id":"n","type":"x-dial","motion":"fast"}`); err != nil {
		t.Errorf("a component's motion prop is its own: %v", err)
	}
}

func TestMotion_BoundsTheLoopsOfATree(t *testing.T) {
	loops := func(n int) string {
		var out []string
		for i := range n {
			out = append(out, fmt.Sprintf(`{"id":"l%d","type":"text","motion":{"loop":"bob"}}`, i))
		}
		return strings.Join(append(out, `{"id":"q","type":"text","motion":{"loop":"none"}}`), ",")
	}
	if err := motionTree(t, loops(MaxLoops)); err != nil {
		t.Errorf("%d loops: %v", MaxLoops, err)
	}
	if err := motionTree(t, loops(MaxLoops+1)); err == nil || !strings.Contains(err.Error(), "over 8") {
		t.Errorf("%d loops: got %v", MaxLoops+1, err)
	}
}

func TestMotion_IsCheckedInAPreparedReaction(t *testing.T) {
	insert := `{"op":"insert","parent":"s","node":{"id":"new","type":"text","motion":{"enter":"explode"}}}`
	for _, op := range []string{
		insert,
		`{"op":"insert","parent":"s","node":{"id":"new","type":"text"}},{"op":"update","id":"new","props":{"motion":{"enter":"explode"}}}`,
		`{"op":"update","id":"b","props":{"on":{"press":{"event":"go","then":[` + insert + `]}}}}`,
	} {
		err := motionTree(t, `{"id":"b","type":"button","text":"Go","on":{"press":{"event":"go","then":[`+op+`]}}}`)
		if err == nil || !strings.Contains(err.Error(), `"new"`) {
			t.Errorf("%s: got %v", op, err)
		}
	}
	if err := motionTree(t, `{"id":"x","type":"x-dial"},{"id":"b","type":"button","text":"Go","on":{"press":{"event":"go","then":[{"op":"update","id":"x","props":{"motion":"fast"}}]}}}`); err != nil {
		t.Errorf("a component's motion prop is its own: %v", err)
	}
}

// A tree stored before motion was read may hold any value there: it must
// not stop a write of anything else, the person's gestures least of all.
func TestMotion_AnOlderValueStopsNoOtherWrite(t *testing.T) {
	root, err := ParseNode([]byte(`{"id":"s","type":"screen","children":[{"id":"old","type":"button","text":"O","motion":"subtle"},{"id":"t","type":"text","text":"T"},
		{"id":"b","type":"button","text":"Go","on":{"press":{"event":"go","claim":true,"then":[{"op":"update","id":"t","props":{"text":"U"}}]}}}]}`))
	if err != nil {
		t.Fatalf("it must read: %v", err)
	}
	tr := Tree{Rev: 1, Root: root}
	for _, op := range []string{
		`{"op":"update","id":"t","props":{"text":"N"}}`,
		`{"op":"update","id":"old","props":{"text":"N"}}`,
		`{"op":"update","id":"old","props":{"on":{"press":{"event":"go"}}}}`,
		`{"op":"insert","parent":"s","node":{"id":"n","type":"text","motion":{"loop":"bob"}}}`,
	} {
		if _, err := motionSend(t, tr, `{"fluid":1,"kind":"patch","ops":[`+op+`]}`); err != nil {
			t.Errorf("%s: %v", op, err)
		}
	}
	if _, err := motionSend(t, tr, `{"fluid":1,"kind":"patch","ops":[{"op":"update","id":"t","props":{"motion":"subtle"}}]}`); err == nil {
		t.Error("a value the patch itself writes is checked")
	}
	if _, applied, err := React(tr, "b", "go", Limits{}); err != nil || !applied {
		t.Errorf("a reaction: applied %v, %v", applied, err)
	}
	if _, err := Claim(tr, "b", "ann", time.Now(), Limits{}); err != nil {
		t.Errorf("a claim: %v", err)
	}
}
