package fluid

import (
	"fmt"
	"strings"
	"testing"
)

func motionTree(t *testing.T, nodes string) error {
	t.Helper()
	root, err := ParseNode([]byte(`{"id":"s","type":"screen","children":[` + nodes + `]}`))
	if err != nil {
		t.Fatalf("a stored tree must read whatever its motion says: %v", err)
	}
	return Validate(root, Limits{})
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
	err := motionTree(t, `{"id":"b","type":"button","text":"Go","on":{"press":{"event":"go","then":[
		{"op":"insert","parent":"s","node":{"id":"new","type":"text","motion":{"enter":"explode"}}}]}}}`)
	if err == nil || !strings.Contains(err.Error(), `"new"`) {
		t.Errorf("got %v", err)
	}
}
