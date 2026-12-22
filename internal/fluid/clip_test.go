package fluid

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const (
	clipSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	clipSHA2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	clipSHA3 = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	clipSHA4 = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

func TestParseNode_TakesClipsWithinTheirRules(t *testing.T) {
	for _, props := range []string{
		`"type":"video","src":{"file":"out/a.mp4"}`,
		`"type":"video","src":{"file":"a.WebM"},"sources":null,"poster":{"file":"a.png"},"label":"A demo","controls":false,"autoplay":true,"loop":true,"muted":true,"start":1.5,"end":4,"fit":"cover","aspect":"16:9"`,
		`"type":"video","sources":[{"src":{"file":"a.mp4"},"type":"video/mp4"},{"src":{"media":"` + clipSHA + `","duration_ms":1000}}]`,
		`"type":"video","src":{"volume":{"name":"v","path":"a.mp4"},"media":"` + clipSHA + `","duration_ms":86400000}`,
		`"type":"video","src":{"file":"a.mp4"},"captions":[{"src":{"file":"en.vtt"},"lang":"en","label":"English","default":true},{"src":{"file":"uk.vtt"},"lang":"uk"}]`,
		`"type":"audio","src":{"file":"a.mp3"},"on":{"play":{"event":"p"},"pause":{"event":"q"},"ended":{"event":"e"},"seek":{"event":"s"}}`,
		`"type":"audio","src":{"file":"a.mp4"}`,
	} {
		if _, err := ParseNode([]byte(`{"id":"v",` + props + `}`)); err != nil {
			t.Errorf("%s: %v", props, err)
		}
	}
}

func TestParseNode_RefusesClipsOutsideTheirRules(t *testing.T) {
	caption := `{"src":{"file":"a.vtt"},"lang":"en"}`
	for _, c := range []struct{ props, want string }{
		{`"type":"video"`, "one of src and sources"},
		{`"type":"video","src":{"file":"a.mp4"},"sources":[{"src":{"file":"a.webm"}}]`, "one of src and sources"},
		{`"type":"video","sources":[]`, "1 to 3"},
		{`"type":"video","sources":[` + strings.Repeat(`{"src":{"file":"a.mp4"}},`, 3) + `{"src":{"file":"a.mp4"}}]`, "1 to 3"},
		{`"type":"video","sources":[{"type":"video/mp4"}]`, "source 0"},
		{`"type":"video","sources":[{"src":{"file":"a.mp4"},"type":"text/html"}]`, "type must be one of"},
		{`"type":"video","sources":[{"src":{"file":"a.mp4"},"codecs":"x"}]`, "source 0"},
		{`"type":"video","src":"https://example.com/a.mp4"`, "must be an object"},
		{`"type":"video","src":{"url":"https://example.com/a.mp4"}`, "names \"url\""},
		{`"type":"video","src":{"file":"a.mp3"}`, "a video of the workspace"},
		{`"type":"video","src":{"file":"a.png"}`, "a video of the workspace"},
		{`"type":"video","src":{"file":"../a.mp4"}`, "a video of the workspace"},
		{`"type":"video","src":{"file":".git/a.mp4"}`, "a video of the workspace"},
		{`"type":"video","src":{"file":"a.mp4","duration_ms":5}`, "goes only beside media"},
		{`"type":"video","src":{"media":"` + clipSHA + `","duration_ms":0}`, "duration_ms"},
		{`"type":"video","src":{"media":"` + clipSHA + `","duration_ms":86400001}`, "duration_ms"},
		{`"type":"video","src":{"file":"a.mp4"},"poster":{"file":"b.mp4"}`, "poster file must be a picture"},
		{`"type":"video","src":{"file":"a.mp4"},"poster":{"media":"` + clipSHA + `","duration_ms":5}`, "duration_ms"},
		{`"type":"video","src":{"file":"a.mp4"},"captions":[{"src":{"file":"a.srt"},"lang":"en"}]`, "WebVTT"},
		{`"type":"video","src":{"file":"a.mp4"},"captions":[{"src":{"file":"a.vtt"}}]`, "language tag"},
		{`"type":"video","src":{"file":"a.mp4"},"captions":[{"src":{"file":"a.vtt"},"lang":"en","label":"` + strings.Repeat("x", MaxDisplayText+1) + `"}]`, "label"},
		{`"type":"video","src":{"file":"a.mp4"},"captions":[` + strings.Repeat(caption+`,`, 8) + caption + `]`, "at most 8"},
		{`"type":"video","src":{"file":"a.mp4"},"captions":[{"src":{"file":"a.vtt"},"lang":"en","default":true},{"src":{"file":"b.vtt"},"lang":"uk","default":true}]`, "default"},
		{`"type":"video","src":{"file":"a.mp4"},"autoplay":"yes"`, "autoplay must be a boolean"},
		{`"type":"video","src":{"file":"a.mp4"},"start":-1`, "start"},
		{`"type":"video","src":{"file":"a.mp4"},"end":86401`, "end"},
		{`"type":"video","src":{"file":"a.mp4"},"end":0`, "end must be after start"},
		{`"type":"video","src":{"file":"a.mp4"},"start":4,"end":4`, "end must be after start"},
		{`"type":"video","src":{"file":"a.mp4"},"fit":"stretch"`, "fit"},
		{`"type":"video","src":{"file":"a.mp4"},"bind":"b"`, "cannot bind"},
		{`"type":"video","src":{"file":"a.mp4"},"from":{"src":"/x"}`, "binds no props"},
		{`"type":"video","src":{"file":"a.mp4"},"on":{"press":{"event":"p"}}`, "no gesture"},
		{`"type":"video","src":{"file":"a.mp4"},"on":{"play":{"event":"x"},"ended":{"event":"x","wake":true}}`, "both send"},
		{`"type":"audio","src":{"file":"a.mp3"},"poster":{"file":"a.png"}`, "no poster"},
		{`"type":"audio","src":{"file":"a.mp3"},"captions":[` + caption + `]`, "no captions"},
		{`"type":"image","src":{"file":"a.mp4"}`, ""}, // Validate's, below
	} {
		_, err := ParseNode([]byte(`{"id":"v",` + c.props + `}`))
		if c.want == "" {
			root, perr := ParseNode([]byte(`{"id":"r","type":"stack","children":[{"id":"v",` + c.props + `}]}`))
			if perr != nil || Validate(root, Limits{}) == nil {
				t.Errorf("%s: parse %v; Validate took it", c.props, perr)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.props, err, c.want)
		}
	}
}

func clipTree(t *testing.T, props string) Tree {
	t.Helper()
	tr, err := ParseTree([]byte(`{"rev":1,"root":{"id":"v",` + props + `}}`))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// A media event carries the position, held to the longest source's length as
// the core read it, or to a day where a source is a live file; ended carries
// nothing.
func TestEventMessage_HoldsAClipsPositionToItsLength(t *testing.T) {
	const on = `,"on":{"play":{"event":"p"},"ended":{"event":"e","wake":true},"seek":{"event":"s"}}`
	pinned := `"type":"video","sources":[{"src":{"media":"` + clipSHA + `","duration_ms":4000}},{"src":{"media":"` + clipSHA2 + `","duration_ms":5000}}]` + on
	live := `"type":"audio","src":{"file":"a.mp3"}` + on
	mixed := `"type":"video","sources":[{"src":{"media":"` + clipSHA + `","duration_ms":4000}},{"src":{"file":"a.webm"}}]` + on
	for _, c := range []struct {
		tree, event, value string
		ok                 bool
	}{
		{pinned, "p", `0`, true},
		{pinned, "s", `5.04`, true},
		{pinned, "s", `6.01`, false},
		{pinned, "s", `-0.1`, false},
		{pinned, "s", `"3"`, false},
		{pinned, "s", `null`, false},
		{pinned, "s", ``, false},
		{pinned, "s", `[1]`, false},
		{pinned, "e", ``, true},
		{pinned, "e", `5`, false},
		{pinned, "pause", `1`, false}, // not declared
		{live, "s", `86400`, true},
		{live, "s", `86401`, false},
		{mixed, "s", `600`, true},
	} {
		_, _, err := EventMessage(clipTree(t, c.tree), "v", c.event, json.RawMessage(c.value), "")
		if (err == nil) != c.ok {
			t.Errorf("%s %q: %v, want ok=%v", c.event, c.value, err, c.ok)
		}
	}
}

const sitesTree = `{"rev":1,"root":{"id":"r","type":"stack","children":[
  {"id":"v","type":"video","sources":[{"src":{"media":"` + clipSHA + `"},"type":"video/mp4"},{"src":{"file":"a.webm"}}],
   "poster":{"media":"` + clipSHA2 + `"},"captions":[{"src":{"file":"en.vtt"},"lang":"en"}]},
  {"id":"a","type":"audio","src":{"file":"s.mp3"}},
  {"id":"i","type":"image","src":{"file":"p.png"}},
  {"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[
    {"op":"replace","id":"b","node":{"id":"b","type":"video","src":{"media":"` + clipSHA3 + `"}}},
    {"op":"update","id":"v","props":{"captions":[{"src":{"media":"` + clipSHA4 + `"},"lang":"en"}]}}]}}}]}}`

// What the page may load is what the drawn tree plays; what the surface
// refers to counts its prepared reactions too.
func TestClipFilesAndMedia_ListWhatTheTreePlays(t *testing.T) {
	tr, err := ParseTree([]byte(sitesTree))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		got, want []string
	}{
		{"ClipFiles", ClipFiles(tr), []string{"a.webm", "en.vtt", "s.mp3"}},
		{"ClipMedia", ClipMedia(tr), []string{clipSHA}},
		{"PictureFiles", PictureFiles(tr), []string{"p.png"}},
		{"PictureMedia", PictureMedia(tr), []string{clipSHA2}},
		{"MediaRefs", MediaRefs(tr), []string{clipSHA2, clipSHA, clipSHA3, clipSHA4}},
		{"ClipNodes", ClipNodes(tr), []string{"v", "a", "b"}},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

// Setting a site in a list changes that entry's src and nothing else.
func TestSourceSite_SetKeepsTheRestOfItsEntry(t *testing.T) {
	tr, err := ParseTree([]byte(sitesTree))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range SourceSites(tr) {
		if s.Role == SiteClip || s.Role == SiteCaptions {
			if err := s.Set(json.RawMessage(`{"media":"` + clipSHA3 + `"}`)); err != nil {
				t.Fatal(err)
			}
			if string(s.Raw()) != `{"media":"`+clipSHA3+`"}` {
				t.Errorf("Raw after Set = %s", s.Raw())
			}
		}
	}
	v := FindNode(tr, "v")
	for k, want := range map[string]string{
		"sources":  `[{"src":{"media":"` + clipSHA3 + `"},"type":"video/mp4"},{"src":{"media":"` + clipSHA3 + `"}}]`,
		"captions": `[{"lang":"en","src":{"media":"` + clipSHA3 + `"}}]`,
		"poster":   `{"media":"` + clipSHA2 + `"}`,
	} {
		if got := string(v.Props[k]); got != want {
			t.Errorf("%s = %s, want %s", k, got, want)
		}
	}
}

// A reaction an update would set is part of the tree: its clips and sources
// are listed, and setting one is written back through every level.
func TestSourceSites_ReachReactionsAnUpdateWouldSet(t *testing.T) {
	deepest := `{"op":"insert","parent":"r","node":{"id":"v","type":"video","src":{"media":"` + clipSHA + `"}}}`
	nest := func(then string) string {
		return `{"op":"update","id":"b","props":{"on":{"press":{"event":"go","then":[` + then + `]}}}}`
	}
	tr, err := ParseTree([]byte(`{"rev":1,"root":{"id":"r","type":"stack","children":[
	  {"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[` + nest(nest(deepest)) + `]}}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := ClipNodes(tr); !reflect.DeepEqual(got, []string{"v"}) {
		t.Errorf("ClipNodes = %v", got)
	}
	sites, write := EditSources(tr)
	if len(sites) != 1 || sites[0].Role != SiteClip || sites[0].Node != "v" {
		t.Fatalf("sites = %+v", sites)
	}
	if err := sites[0].Set(json.RawMessage(`{"media":"` + clipSHA2 + `"}`)); err != nil {
		t.Fatal(err)
	}
	if err := write(); err != nil {
		t.Fatal(err)
	}
	if got := MediaRefs(tr); !reflect.DeepEqual(got, []string{clipSHA2}) {
		t.Errorf("after Set the tree holds %v", got)
	}
}

// An update's sources are read as what its target shows them as.
func TestSourceSites_AnUpdateTakesItsTargetsRole(t *testing.T) {
	upd := func(id string) string {
		return `{"op":"update","id":"` + id + `","props":{"src":{"inbox":"a"},"sources":[{"src":{"inbox":"b"}}]}}`
	}
	tr, err := ParseTree([]byte(`{"rev":1,"root":{"id":"r","type":"stack","children":[
	  {"id":"i","type":"image"},{"id":"x","type":"x-gallery"},{"id":"v","type":"video","src":{"file":"a.mp4"}},
	  {"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[` + upd("i") + `,` + upd("x") + `,` + upd("v") + `,` + upd("later") + `,` + upd("b") + `,
	    {"op":"replace","id":"b","node":{"id":"b","type":"audio","src":{"file":"a.mp3"}}}]}}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]SiteRole{}
	for _, s := range SourceSites(tr) {
		if src, _ := ParseSource(s.Raw()); src.Kind == SourceInbox {
			got[s.Node] = append(got[s.Node], s.Role)
		}
	}
	want := map[string][]SiteRole{"i": {SitePicture}, "x": {SitePicture}, "v": {SiteClip, SiteClip}, "b": {SiteClip, SiteClip}, "later": {SiteUpdate, SiteClip}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("roles = %v, want %v", got, want)
	}
}

// A length written for one file never stays beside another's hash.
func TestWithMedia_DropsTheOldLength(t *testing.T) {
	got, err := WithMedia(json.RawMessage(`{"inbox":"a.mp4","media":"`+clipSHA+`","duration_ms":9}`), clipSHA2, 0)
	if err != nil || string(got) != `{"inbox":"a.mp4","media":"`+clipSHA2+`"}` {
		t.Errorf("%s, %v", got, err)
	}
}

func TestClipFileType_ByExtensionOfAPlainPath(t *testing.T) {
	for rel, want := range map[string]string{
		"a.mp4": "video/mp4", "d/a.M4V": "video/mp4", "a.webm": "video/webm", "a.m4a": "audio/mp4", "a.opus": "audio/ogg",
		"a.wav": "audio/wav", "a.vtt": "text/vtt", "a.png": "", "a.html": "", ".a.mp4": "", "d/../a.mp4": "", "/a.mp4": "",
		`d\a.mp4`: "", ".git/a.mp4": "", "": "",
	} {
		if got := ClipFileType(rel); got != want {
			t.Errorf("%q = %q, want %q", rel, got, want)
		}
	}
}

// Reactions set by updates nest only so deep in a tree being written, and a
// tree at the bound is still quick to walk; one stored deeper still reads.
func TestValidate_BoundsReactionsNestedInUpdates(t *testing.T) {
	tree := func(levels int) string {
		then := `{"op":"remove","id":"z"}`
		for range levels {
			then = `{"op":"update","id":"b","props":{"on":{"press":{"event":"go","then":[` + then + `]}}}}`
		}
		return `{"rev":1,"root":{"id":"r","type":"stack","children":[{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[` + then + `]}}}]}}`
	}
	for levels, ok := range map[int]bool{maxNestedReactions: true, maxNestedReactions + 1: false, 20: false} {
		tr, err := ParseTree([]byte(tree(levels)))
		if err != nil {
			t.Fatalf("%d levels no longer read: %v", levels, err)
		}
		if err := Validate(tr.Root, Limits{}); (err == nil) != ok {
			t.Errorf("%d levels: %v, want ok=%v", levels, err, ok)
		}
	}
}

// A list no clip takes is not walked past what one does.
func TestSourceSites_StopsAtWhatAClipTakes(t *testing.T) {
	many := strings.TrimSuffix(strings.Repeat(`{"src":{"file":"a.mp4"}},`, 500), ",")
	tr := clipTree(t, `"type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"later","props":{"sources":[`+many+`]}}]}}`)
	if n := len(SourceSites(tr)); n != MaxClipSources {
		t.Errorf("%d sites, want %d", n, MaxClipSources)
	}
}
