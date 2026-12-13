package builtin

import (
	"encoding/json"
	"strings"
	"testing"
)

// RFC IC 3.1: a document source declares its kind. Only a peer loomcycle is
// built; the kinds reserved for later phases are refused when the source is
// authored, so a tenant never holds a source no sync can serve.
func TestDocumentSourceDef_KindNotBuiltYetIsRefused(t *testing.T) {
	tool, run, cleanup := documentSourceDefFixture(t)
	defer cleanup()
	exec := func(body string) (bool, string) {
		t.Helper()
		res, err := tool.Execute(run, json.RawMessage(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		return !res.IsError, res.Text
	}
	for _, kind := range []string{"git", "skybits", "google_docs"} {
		ok, text := exec(`{"op":"create","name":"src-` + kind + `","overlay":{"kind":"` + kind + `","config":{"base_url":"https://local.example.com"}}}`)
		if ok || !strings.Contains(text, "not built yet") {
			t.Errorf("kind %s was accepted or refused without saying it is not built: ok=%v %s", kind, ok, text)
		}
	}
	ok, text := exec(`{"op":"create","name":"peer","overlay":{"kind":"loomcycle","config":{"base_url":"https://local.example.com"}}}`)
	if !ok {
		t.Fatalf("kind loomcycle was refused: %s", text)
	}
	def, _ := json.Marshal(decodeResult(t, text)["definition"])
	if !strings.Contains(string(def), `"kind":"loomcycle"`) {
		t.Errorf("definition = %s, want kind loomcycle kept", def)
	}
}
