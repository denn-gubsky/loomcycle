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

// Two gestures may send one event: a value either could carry passes, and
// only the gestures on the event's own channel count.
func TestEventMessage_TakesWhatAnyGestureOfTheEventCarries(t *testing.T) {
	tr := clipTree(t, `"type":"video","src":{"file":"a.mp4"},"on":{"pause":{"event":"stop"},"ended":{"event":"stop"}}`)
	for v, ok := range map[string]bool{``: true, `3`: true, `"x"`: false} {
		if _, _, err := EventMessage(tr, "v", "stop", json.RawMessage(v), ""); (err == nil) != ok {
			t.Errorf("%q: %v, want ok=%v", v, err, ok)
		}
	}
	split := clipTree(t, `"type":"video","src":{"file":"a.mp4"},"on":{"pause":{"event":"stop"},"ended":{"event":"stop","wake":true}}`)
	msg := []byte(`{"fluid":1,"kind":"event","rev":1,"node":"v","name":"stop","value":3}`)
	if err := CheckMessage(split, ChannelEvents, msg); err == nil {
		t.Error("ended's channel took pause's value")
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
		{"MediaRefs", MediaRefs(tr), []string{clipSHA2, clipSHA, clipSHA4, clipSHA3}},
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

// A length written for one file never stays beside another's hash.
func TestWithMedia_DropsTheOldLength(t *testing.T) {
	got, err := WithMedia(json.RawMessage(`{"inbox":"a.mp4","media":"`+clipSHA+`","duration_ms":9}`), clipSHA2)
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
