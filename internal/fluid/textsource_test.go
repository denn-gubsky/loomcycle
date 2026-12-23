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
