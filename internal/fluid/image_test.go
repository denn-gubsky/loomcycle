package fluid

import (
	"slices"
	"strings"
	"testing"
)

const testSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// writeNode checks raw as a tree being written is checked: parsed, then
// Validate.
func writeNode(raw string) error {
	n, err := ParseNode([]byte(raw))
	if err != nil {
		return err
	}
	return Validate(n, Limits{})
}

// RFC IR §4.1, §4.3: what the write path refuses of an image's sources and
// layout props, before any tree is stored or any source is read.
func TestParseNode_RefusesImagePropsOutsideTheirRules(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"src not an object", `{"id":"a","type":"image","src":"pics/a.png"}`, "src must be an object"},
		{"src empty", `{"id":"a","type":"image","src":{}}`, "must name one of"},
		{"src unknown source", `{"id":"a","type":"image","src":{"url":"https://x/a.png"}}`, `names "url"`},
		{"src two sources", `{"id":"a","type":"image","src":{"file":"a.png","inbox":"a.png"}}`, "names both"},
		{"src file with media", `{"id":"a","type":"image","src":{"file":"a.png","media":"` + testSHA + `"}}`, "never pinned"},
		{"file not a picture", `{"id":"a","type":"image","src":{"file":"a.txt"}}`, "file must be a picture"},
		{"file escapes", `{"id":"a","type":"image","src":{"file":"../a.png"}}`, "file must be a picture"},
		{"file dot-file", `{"id":"a","type":"image","src":{"file":".git/a.png"}}`, "file must be a picture"},
		{"media short", `{"id":"a","type":"image","src":{"media":"abc"}}`, "media must be a sha256"},
		{"media upper case", `{"id":"a","type":"image","src":{"media":"` + strings.ToUpper(testSHA) + `"}}`, "media must be a sha256"},
		{"document no scope", `{"id":"a","type":"image","src":{"document":{"chunk_id":"c1"}}}`, "document must be"},
		{"document bad scope", `{"id":"a","type":"image","src":{"document":{"scope":"world","chunk_id":"c1"}}}`, "document must be"},
		{"document extra key", `{"id":"a","type":"image","src":{"document":{"scope":"user","chunk_id":"c1","rev":2}}}`, "document must be"},
		{"document bad chunk", `{"id":"a","type":"image","src":{"document":{"scope":"user","chunk_id":"a/b"}}}`, "document must be"},
		{"volume absolute path", `{"id":"a","type":"image","src":{"volume":{"name":"m","path":"/etc/a.png"}}}`, "volume must be"},
		{"volume parent path", `{"id":"a","type":"image","src":{"volume":{"name":"m","path":"x/../../a.png"}}}`, "volume must be"},
		{"volume name slash", `{"id":"a","type":"image","src":{"volume":{"name":"a/b","path":"a.png"}}}`, "volume must be"},
		{"inbox empty", `{"id":"a","type":"image","src":{"inbox":""}}`, "inbox must be"},
		{"inbox control char", `{"id":"a","type":"image","src":{"inbox":"a\u0007.png"}}`, "inbox must be"},
		{"src with emoji", `{"id":"a","type":"image","emoji":"🦉","src":{"inbox":"a.png"}}`, "shows no emoji"},
		{"src with file", `{"id":"a","type":"image","file":"a.png","src":{"inbox":"a.png"}}`, "shows no file"},
		{"poster bad", `{"id":"a","type":"image","emoji":"🦉","poster":{"file":"a.mp4"}}`, "poster file must be a picture"},
		{"fit unknown", `{"id":"a","type":"image","emoji":"x","fit":"fill"}`, "fit must be one of"},
		{"aspect unknown", `{"id":"a","type":"image","emoji":"x","aspect":"2:1"}`, "aspect must be one of"},
		{"width a number", `{"id":"a","type":"image","emoji":"x","width":200}`, "width must be one of"},
		{"shape unknown", `{"id":"a","type":"image","emoji":"x","shape":"hexagon"}`, "shape must be one of"},
		{"caption too long", `{"id":"a","type":"image","emoji":"x","caption":"` + strings.Repeat("c", MaxDisplayText+1) + `"}`, "caption must be text"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wantInvalid(t, writeNode(c.raw), c.want)
		})
	}
}

func TestParseNode_TakesImagesWithinTheirRules(t *testing.T) {
	for _, raw := range []string{
		`{"id":"a","type":"image","src":{"file":"pics/owl.avif"},"alt":"an owl","fit":"cover","aspect":"16:9","width":"full","shape":"rounded","caption":"Our owl"}`,
		`{"id":"a","type":"image","src":{"document":{"scope":"tenant","chunk_id":"9f2c"}},"poster":{"media":"` + testSHA + `"}}`,
		`{"id":"a","type":"image","src":{"document":{"scope":"user","chunk_id":"9f2c"},"media":"` + testSHA + `"}}`,
		`{"id":"a","type":"image","src":{"volume":{"name":"media","path":"clips/a.png"}},"shape":"circle","width":"xs"}`,
		`{"id":"a","type":"image","src":{"inbox":"att/photo 1.jpg"}}`,
		`{"id":"a","type":"image","src":{"media":"` + testSHA + `"}}`,
		`{"id":"a","type":"image","src":null,"emoji":"🦉"}`,
		// What a tree stored before src still reads, two ways included.
		`{"id":"a","type":"image","emoji":"🦉","file":"a.png","alt":"x"}`,
	} {
		if err := writeNode(raw); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestPictureFilesAndMedia_ListWhatImagesShow(t *testing.T) {
	sha2 := strings.Repeat("e", 64)
	tree := mustTree(t, `{"rev":1,"root":{"id":"r","type":"stack","children":[
		{"id":"a","type":"image","file":"old.png"},
		{"id":"b","type":"image","src":{"file":"new.webp"},"poster":{"file":"still.png"}},
		{"id":"c","type":"image","src":{"document":{"scope":"user","chunk_id":"c1"},"media":"`+testSHA+`"},"poster":{"media":"`+sha2+`"}},
		{"id":"d","type":"image","src":{"media":"`+testSHA+`"}},
		{"id":"e","type":"image","src":{"inbox":"x.png"}},
		{"id":"f","type":"text","text":"x","src":{"media":"`+strings.Repeat("f", 64)+`"}}
	]}}`)
	if got, want := PictureFiles(tree), []string{"old.png", "new.webp", "still.png"}; !slices.Equal(got, want) {
		t.Errorf("PictureFiles = %v, want %v", got, want)
	}
	// A text node's src is no picture; an unpinned store source names no
	// hash yet.
	if got, want := PictureMedia(tree), []string{testSHA, sha2}; !slices.Equal(got, want) {
		t.Errorf("PictureMedia = %v, want %v", got, want)
	}
}

// A prepared reaction's nodes show nothing until applied, so the page may
// not load their media yet.
func TestPictureMedia_LeavesOutAPreparedReactionsNodes(t *testing.T) {
	tree := mustTree(t, `{"rev":1,"root":{"id":"r","type":"stack","children":[
		{"id":"b","type":"button","label":"Go","on":{"press":{"event":"go","then":[
			{"op":"replace","id":"b","node":{"id":"b","type":"image","src":{"media":"`+testSHA+`"}}}]}}}
	]}}`)
	if got := PictureMedia(tree); len(got) != 0 {
		t.Errorf("PictureMedia = %v, want none", got)
	}
}

// An image took any prop before the rules above, and a stored tree is
// re-read by ParseTree on every load: one written then must still read,
// or the surface stops. Its odd props name no picture and no media.
func TestParseTree_StillReadsAnImageStoredBeforeItsRules(t *testing.T) {
	tree := mustTree(t, `{"rev":1,"root":{"id":"r","type":"stack","children":[
		{"id":"a","type":"image","emoji":"🦉","width":320,"fit":"fill","shape":"square","caption":{"text":"x"}},
		{"id":"b","type":"image","emoji":"🦉","src":"https://example.com/x.png","poster":{"url":"x"}},
		{"id":"c","type":"image","file":"a.png","src":{"file":"b.png","media":"`+testSHA+`"}}
	]}}`)
	if got, want := PictureFiles(tree), []string{"a.png", "b.png"}; !slices.Equal(got, want) {
		t.Errorf("PictureFiles = %v, want %v", got, want)
	}
	if got := PictureMedia(tree); !slices.Equal(got, []string{testSHA}) {
		t.Errorf("PictureMedia = %v", got)
	}
}

// A prepared reaction's image is held to the rules when the tree is
// written, not only when the person triggers it.
func TestValidate_RefusesABadImageInAPreparedReaction(t *testing.T) {
	err := writeNode(`{"id":"b","type":"button","label":"Go","on":{"press":{"event":"go","then":[
		{"op":"replace","id":"b","node":{"id":"b","type":"image","src":{"url":"https://x/a.png"}}}]}}}`)
	wantInvalid(t, err, `names "url"`)
}

// Two sources that read the same file share a Key whatever hash they
// carry; WithMedia sets the hash and keeps the rest.
func TestParseSource_KeyIgnoresTheHashAndWithMediaKeepsTheRest(t *testing.T) {
	a, ok1 := ParseSource([]byte(`{"volume":{"name":"docs","path":"a.png"}}`))
	b, ok2 := ParseSource([]byte(`{"media":"` + testSHA + `","volume":{"path":"a.png","name":"docs"}}`))
	c, ok3 := ParseSource([]byte(`{"volume":{"name":"docs","path":"b.png"}}`))
	if !ok1 || !ok2 || !ok3 || a.Key() != b.Key() || a.Key() == c.Key() || !a.IsStore() || b.Media != testSHA {
		t.Fatalf("a=%+v b=%+v c=%+v", a, b, c)
	}
	if _, ok := ParseSource([]byte(`"pics/a.png"`)); ok {
		t.Error("a string parsed as a source")
	}
	raw, err := WithMedia([]byte(`{"document":{"scope":"user","chunk_id":"c1"},"media":"`+strings.Repeat("0", 64)+`"}`), testSHA, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := ParseSource(raw)
	if !ok || got.Kind != SourceDocument || got.ChunkID != "c1" || got.Media != testSHA {
		t.Errorf("WithMedia gave %s", raw)
	}
}

func TestParseNode_VolumeNameFollowsTheReferenceRule(t *testing.T) {
	for _, name := range []string{"..", ".hidden", " docs", "a.b", strings.Repeat("v", 65)} {
		raw := `{"id":"a","type":"image","src":{"volume":{"name":"` + name + `","path":"a.png"}}}`
		wantInvalid(t, writeNode(raw), "volume must be")
	}
	if err := writeNode(`{"id":"a","type":"image","src":{"volume":{"name":"Media_01-x","path":"a.png"}}}`); err != nil {
		t.Error(err)
	}
}
