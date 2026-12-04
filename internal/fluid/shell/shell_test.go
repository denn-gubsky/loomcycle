package shell

import (
	"strings"
	"testing"
)

// The page's three files are served, by their paths and types; anything
// else is no asset, so the route answers it 404.
func TestAsset_ServesThePageAndNothingElse(t *testing.T) {
	for p, want := range map[string]string{
		"/": "text/html", "/index.html": "text/html", "/shell.js": "text/javascript", "/shell.css": "text/css",
	} {
		b, ct, ok := Asset(p)
		if !ok || len(b) == 0 || !strings.HasPrefix(ct, want) {
			t.Errorf("Asset(%q) = %d bytes, %q, %v", p, len(b), ct, ok)
		}
	}
	for _, p := range []string{"/shell.py", "/tree.json", "/../go.mod", "/files/x.png", "/_fluid/tree", "/index.htm"} {
		if _, _, ok := Asset(p); ok {
			t.Errorf("Asset(%q) served something", p)
		}
	}
}

// The page reaches only the core's own paths: its data, its pictures and
// its posts all go to ./_fluid/, and it acts only on the person's gestures.
func TestPage_TalksOnlyToTheCoresPaths(t *testing.T) {
	js, _, _ := Asset("/shell.js")
	src := string(js)
	for _, want := range []string{`"./_fluid/stream"`, `"./_fluid/event"`, `"./_fluid/state"`, `"./_fluid/files/"`, "isTrusted"} {
		if !strings.Contains(src, want) {
			t.Errorf("shell.js lacks %s", want)
		}
	}
	for _, gone := range []string{`"./stream"`, `"./event"`, `"./state"`, `"./files/"`} {
		if strings.Contains(src, gone) {
			t.Errorf("shell.js still reaches %s", gone)
		}
	}
}
