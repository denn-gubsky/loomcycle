package fluid

import (
	"strings"
	"testing"
)

func TestTextSource_Shape(t *testing.T) {
	const doc = `"document":{"scope":"user","chunk_id":"c1"}`
	for src, ok := range map[string]bool{
		`{` + doc + `}`: true, `{` + doc + `,"revision":3}`: true, `null`: true,
		`{` + doc + `,"revision":0}`: false, `{` + doc + `,"media":"x"}`: false,
		`{"revision":3}`: false, `{"file":"a.md"}`: false, `"c1"`: false,
		`{"document":{"scope":"all","chunk_id":"c1"}}`:           false,
		`{"document":{"scope":"user","chunk_id":"c1","at":"x"}}`: false,
	} {
		for _, typ := range []string{"text", "markdown"} {
			raw := `{"id":"r","type":"stack","children":[{"id":"a","type":"` + typ + `","src":` + src + `}]}`
			n, err := ParseNode([]byte(raw))
			if err != nil {
				t.Fatalf("a stored tree reads whatever its src: %v", err)
			}
			if err := Validate(n, Limits{}); (err == nil) != ok {
				t.Errorf("%s %s: err = %v, want ok %v", typ, src, err, ok)
			}
		}
	}
	n, err := ParseNode([]byte(`{"id":"a","type":"text","from":{"text":"/x"},"src":{` + doc + `}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(n, Limits{}); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("src and from.text: %v", err)
	}
}

// A reaction's update of a text is not a picture's.
func TestTextSource_AnUpdateOfATextIsNoMediaSite(t *testing.T) {
	tree, err := ParseTree([]byte(`{"rev":1,"root":{"id":"r","type":"stack","children":[{"id":"a","type":"text"},{"id":"i","type":"image","emoji":"x"},
		{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[
			{"op":"update","id":"a","props":{"src":{"document":{"scope":"user","chunk_id":"c1"}}}},
			{"op":"update","id":"i","props":{"src":{"document":{"scope":"user","chunk_id":"c2"}}}}]}}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	texts, _ := EditTexts(tree)
	media := SourceSites(tree)
	if len(texts) != 1 || texts[0].Node != "a" || len(media) != 1 || media[0].Node != "i" {
		t.Errorf("texts %+v, media %+v", texts, media)
	}
}

func TestTextSource_AnUpdateItCannotPlaceIsRefused(t *testing.T) {
	const doc = `{"document":{"scope":"user","chunk_id":"c1"}}`
	for _, c := range []struct{ name, extra, src, want string }{
		{"a picture's source for a text", "", `{"file":"a.png"}`, "a text's src must be"},
		{"a text here and a picture there", `,{"op":"replace","id":"a","node":{"id":"a","type":"image","emoji":"x"}}`, doc, "replace the node instead"},
	} {
		n, err := ParseNode([]byte(`{"id":"r","type":"stack","children":[{"id":"a","type":"text","text":"x"},
			{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"a","props":{"src":` + c.src + `}}` + c.extra + `]}}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := Validate(n, Limits{}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// A patch's copy shares nothing with the tree it was made from, its prepared
// reactions included.
func TestNode_CloneCopiesPreparedReactions(t *testing.T) {
	n, err := ParseNode([]byte(`{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"b","props":{"label":"y"}},{"op":"replace","id":"b","node":{"id":"b","type":"text","text":"z"}}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	c := n.clone().On["press"].Then
	c[0].Props["label"], c[1].Node.Props["text"] = []byte(`"changed"`), []byte(`"changed"`)
	if then := n.On["press"].Then; string(then[0].Props["label"]) != `"y"` || string(then[1].Node.Props["text"]) != `"z"` {
		t.Error("the copy's reaction is the original's")
	}
}
