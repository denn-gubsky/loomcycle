package fluid

import "testing"

// TestThenLeaks_AnIdThatJSONEscapesIsStillFound pins that thenLeaks looks a
// hidden id up in the then's JSON text in its JSON-escaped form. Ids are
// validated to [A-Za-z0-9_-] today, so this guards the function against a
// looser id rule later: a raw lookup of `a"b` misses the escaped `a\"b` and
// would let a then naming a hidden node through.
func TestThenLeaks_AnIdThatJSONEscapesIsStillFound(t *testing.T) {
	for _, id := range []string{`a"b`, `a\b`, "a<b", "plain"} {
		then := []PatchOp{{Op: "remove", ID: id}}
		if !thenLeaks(then, map[string]bool{id: true}) {
			t.Errorf("id %q: thenLeaks = false, want true", id)
		}
		if thenLeaks(then, map[string]bool{"other": true}) {
			t.Errorf("id %q: thenLeaks with an unrelated hidden id = true, want false", id)
		}
	}
}
