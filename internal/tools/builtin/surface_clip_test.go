package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// RFC IR §12, PR 4: video, sound and captions are pinned from a volume or
// the inbox, as pictures are.

// clipFixture is a pinFixture that may show clips, its volume holding the
// checker's samples (each tagged SECRETPLACE) and a caption file.
func clipFixture(t *testing.T, toolset ...string) *pinFixture {
	t.Helper()
	f := newPinFixture(t, toolset...)
	f.s.Config.Media.Video = true
	for _, name := range []string{"h264-aac.mp4", "vp9-opus.webm", "aac.m4a", "tags.mp3"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "fluid", "media", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		f.write(t, name, b)
	}
	f.write(t, "en.vtt", []byte("WEBVTT\n\n00:00.000 --> 00:01.000\nhello\n"))
	return f
}

func (f *pinFixture) write(t *testing.T, name string, b []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.docs, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *pinFixture) usage(t *testing.T) int64 {
	t.Helper()
	n, err := f.st.SurfaceMediaUsage(f.ctx, "tnt")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func vol(name string) string { return `{"volume":{"name":"docs","path":"` + name + `"}}` }

// kept is what the tenant holds under sha, with its bytes.
func (f *pinFixture) kept(t *testing.T, sha string) (store.SurfaceMedia, []byte) {
	t.Helper()
	m, err := f.st.SurfaceMediaStat(f.ctx, "tnt", sha)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(store.OpenSurfaceMedia(f.ctx, f.st, m))
	if err != nil {
		t.Fatal(err)
	}
	return m, b
}

func TestPinMedia_PinsClipsAndCaptionsFromAVolume(t *testing.T) {
	f := clipFixture(t)
	forged := strings.Repeat("a", 64)
	next := pinTree(t,
		// A hash and a length the agent wrote are the core's to replace.
		`{"id":"v","type":"video","src":{"volume":{"name":"docs","path":"h264-aac.mp4"},"media":"`+forged+`","duration_ms":9000000}}`,
		`{"id":"w","type":"video","sources":[{"src":`+vol("vp9-opus.webm")+`,"type":"video/webm"},{"src":{"file":"live.mp4"}}],"captions":[{"src":`+vol("en.vtt")+`,"lang":"en"}]}`,
		`{"id":"a","type":"audio","src":`+vol("h264-aac.mp4")+`}`,
		`{"id":"s","type":"audio","src":`+vol("tags.mp3")+`}`)
	f.mustPin(t, fluid.Tree{}, next)

	for id, want := range map[string]string{"v": "video/mp4", "a": "video/mp4", "s": "audio/mpeg"} {
		src := srcOf(t, next, id, "src")
		m, b := f.kept(t, src.Media)
		if m.MediaType != want || src.Media == forged || m.SHA256 != shaOf(b) || m.DurationMS < 900 || src.DurationMS != m.DurationMS {
			t.Errorf("%s: source %+v names %s of %d ms", id, src, m.MediaType, m.DurationMS)
		}
		if bytes.Contains(b, []byte("SECRETPLACE")) {
			t.Errorf("%s: its tags were kept", id)
		}
	}
	var sources, captions []struct{ Src json.RawMessage }
	w := fluid.FindNode(next, "w")
	if json.Unmarshal(w.Props["sources"], &sources) != nil || json.Unmarshal(w.Props["captions"], &captions) != nil {
		t.Fatal("the lists no longer read")
	}
	webm, _ := fluid.ParseSource(sources[0].Src)
	live, _ := fluid.ParseSource(sources[1].Src)
	vtt, _ := fluid.ParseSource(captions[0].Src)
	if m, _ := f.kept(t, webm.Media); m.MediaType != "video/webm" || webm.DurationMS != m.DurationMS || live.Media != "" {
		t.Errorf("sources: %+v (%s), %+v", webm, m.MediaType, live)
	}
	if m, b := f.kept(t, vtt.Media); m.MediaType != "text/vtt" || !strings.HasPrefix(string(b), "WEBVTT") || vtt.DurationMS != 0 {
		t.Errorf("captions: %+v (%s)", vtt, m.MediaType)
	}

	// What the surface holds is not read again, and its length stays the
	// core's whatever the agent sends beside the hash.
	if err := os.Remove(filepath.Join(f.docs, "h264-aac.mp4")); err != nil {
		t.Fatal(err)
	}
	held := srcOf(t, next, "v", "src")
	for _, length := range []string{"", `,"duration_ms":86000000`} {
		again := pinTree(t, `{"id":"v","type":"video","src":{"volume":{"name":"docs","path":"h264-aac.mp4"},"media":"`+held.Media+`"`+length+`}}`)
		f.mustPin(t, next, again)
		if got := srcOf(t, again, "v", "src"); got != held {
			t.Errorf("sent with %q it reads %+v, want %+v", length, got, held)
		}
	}
}

// A reaction's update names a node the tree may not hold yet: its file is
// pinned as what its name says.
func TestPinMedia_AnUpdateOfAnUnknownNodeIsPinnedByName(t *testing.T) {
	f := clipFixture(t)
	f.write(t, "owl.png", pngWithExif(t))
	for name, want := range map[string]string{"h264-aac.mp4": "video/mp4", "tags.mp3": "audio/mpeg", "en.vtt": "text/vtt", "owl.png": "image/png"} {
		next := pinTree(t, `{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"later","props":{"src":`+vol(name)+`}}]}}}`)
		f.mustPin(t, fluid.Tree{}, next)
		refs := fluid.MediaRefs(next)
		if len(refs) != 1 {
			t.Fatalf("%s: refs %v", name, refs)
		}
		if m, _ := f.kept(t, refs[0]); m.MediaType != want {
			t.Errorf("%s was pinned as %s", name, m.MediaType)
		}
	}
	f.s.Config.Media.Video = false
	next := pinTree(t, `{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"later","props":{"src":`+vol("tags.mp3")+`}}]}}}`)
	if res, ok := f.s.pinMedia(f.ctx, "tnt", fluid.Tree{}, next); ok || !strings.Contains(res.Text, "media_video_off") {
		t.Errorf("with video off: %v %s", ok, res.Text)
	}
}

// A bare hash shows what the tenant holds under it where the node takes it,
// with the length the core read.
func TestPinMedia_ABareHashMustFitItsNode(t *testing.T) {
	f := clipFixture(t)
	f.write(t, "owl.png", pngWithExif(t))
	from := pinTree(t, `{"id":"p","type":"image","src":`+vol("owl.png")+`}`, `{"id":"v","type":"video","src":`+vol("h264-aac.mp4")+`,"captions":[{"src":`+vol("en.vtt")+`,"lang":"en"}]}`, `{"id":"s","type":"audio","src":`+vol("tags.mp3")+`}`)
	f.mustPin(t, fluid.Tree{}, from)
	picture, video, sound := srcOf(t, from, "p", "src"), srcOf(t, from, "v", "src"), srcOf(t, from, "s", "src")
	var vtt string
	for _, sha := range fluid.MediaRefs(from) {
		if sha != picture.Media && sha != video.Media && sha != sound.Media {
			vtt = sha
		}
	}
	bare := func(sha string) string { return `{"media":"` + sha + `","duration_ms":7}` }
	for name, c := range map[string]struct {
		node   string
		length int64
		want   string
	}{
		"video on a video":     {`{"id":"n","type":"video","src":` + bare(video.Media) + `}`, video.DurationMS, ""},
		"video on an audio":    {`{"id":"n","type":"audio","src":` + bare(video.Media) + `}`, video.DurationMS, ""},
		"sound on an audio":    {`{"id":"n","type":"audio","src":` + bare(sound.Media) + `}`, sound.DurationMS, ""},
		"sound on a video":     {`{"id":"n","type":"video","src":` + bare(sound.Media) + `}`, 0, "takes a video"},
		"picture on a video":   {`{"id":"n","type":"video","src":` + bare(picture.Media) + `}`, 0, "takes a video"},
		"captions on an audio": {`{"id":"n","type":"audio","src":` + bare(vtt) + `}`, 0, "takes a video or a sound"},
		"video on an image":    {`{"id":"n","type":"image","src":{"media":"` + video.Media + `"}}`, 0, "takes a picture"},
		"video as a poster":    {`{"id":"n","type":"video","src":{"file":"a.mp4"},"poster":{"media":"` + video.Media + `"}}`, 0, "takes a picture"},
		"video as captions":    {`{"id":"n","type":"video","src":{"file":"a.mp4"},"captions":[{"src":{"media":"` + video.Media + `"},"lang":"en"}]}`, 0, "takes WebVTT"},
		"one nobody holds":     {`{"id":"n","type":"video","src":` + bare(strings.Repeat("c", 64)) + `}`, 0, "media_unknown"},
	} {
		// The surface showing the hash elsewhere does not make it fit here.
		next := pinTree(t, c.node)
		res, ok := f.s.pinMedia(f.ctx, "tnt", from, next)
		if ok != (c.want == "") || !strings.Contains(res.Text, c.want) {
			t.Errorf("%s: ok=%v %s", name, ok, res.Text)
			continue
		}
		if ok {
			if got := srcOf(t, next, "n", "src"); got.DurationMS != c.length {
				t.Errorf("%s: length %d, want %d", name, got.DurationMS, c.length)
			}
		}
	}
	// Another tenant holds none of them.
	if res, ok := f.s.pinMedia(f.ctx, "other", fluid.Tree{}, pinTree(t, `{"id":"n","type":"video","src":`+bare(video.Media)+`}`)); ok || !strings.Contains(res.Text, "media_unknown") {
		t.Errorf("another tenant: %v %s", ok, res.Text)
	}
}

func TestPinMedia_RefusesAClipItCannotShow(t *testing.T) {
	mp4, err := os.ReadFile(filepath.Join("..", "..", "fluid", "media", "testdata", "h264-aac.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	node := func(typ, src string) string { return `{"id":"n","type":"` + typ + `","src":` + src + `}` }
	for name, c := range map[string]struct {
		node  string
		setup func(*pinFixture)
		want  []string
	}{
		"a name that lies":     {node("video", vol("lie.webm")), func(f *pinFixture) { f.write(t, "lie.webm", mp4) }, []string{"media_type_refused", "its bytes are video/mp4"}},
		"a video named a song": {node("audio", vol("lie.m4a")), func(f *pinFixture) { f.write(t, "lie.m4a", mp4) }, []string{"media_type_refused", "its bytes are video/mp4"}},
		"a sound on a video":   {node("video", vol("aac.m4a")), nil, []string{"media_type_refused", "takes a video"}},
		"no clip's name":       {node("video", vol("en.vtt")), nil, []string{"media_type_refused", "ends .mp4"}},
		"not a clip":           {node("video", vol("text.mp4")), func(f *pinFixture) { f.write(t, "text.mp4", []byte("just some text")) }, []string{"media_type_refused"}},
		"cut short":            {node("video", vol("cut.mp4")), func(f *pinFixture) { f.write(t, "cut.mp4", mp4[:len(mp4)/2]) }, []string{"media_malformed"}},
		"empty":                {node("video", vol("none.mp4")), func(f *pinFixture) { f.write(t, "none.mp4", nil) }, []string{"media_type_refused", "is empty"}},
		"not there":            {node("video", vol("gone.mp4")), nil, []string{"media_unavailable"}},
		"outside the volume": {node("video", vol("link.mp4")), func(f *pinFixture) {
			out := filepath.Join(t.TempDir(), "out.mp4")
			if os.WriteFile(out, mp4, 0o600) != nil || os.Symlink(out, filepath.Join(f.docs, "link.mp4")) != nil {
				t.Fatal("cannot set up the link")
			}
		}, []string{"media_unavailable"}},
		"over the bound":   {node("audio", vol("big.mp3")), func(f *pinFixture) { f.s.Config.Media.MaxAudioMB = 1; f.write(t, "big.mp3", make([]byte, 1<<20+1)) }, []string{"over the 1048576-byte limit"}},
		"over the tenant":  {node("audio", vol("big.mp3")), func(f *pinFixture) { f.s.Config.Media.MaxTenantMB = 1; f.write(t, "big.mp3", make([]byte, 1<<20+1)) }, []string{"media_quota", "room to be checked"}},
		"captions by name": {`{"id":"n","type":"video","src":{"file":"a.mp4"},"captions":[{"src":` + vol("tags.mp3") + `,"lang":"en"}]}`, nil, []string{"media_type_refused", "ends .vtt"}},
		"captions by type": {`{"id":"n","type":"video","src":{"file":"a.mp4"},"captions":[{"src":` + vol("srt.vtt") + `,"lang":"en"}]}`, func(f *pinFixture) { f.write(t, "srt.vtt", []byte("1\n00:00 --> 00:01\nhi")) }, []string{"media_type_refused", "WEBVTT"}},
	} {
		f := clipFixture(t)
		if c.setup != nil {
			c.setup(f)
		}
		res, ok := f.s.pinMedia(f.ctx, "tnt", fluid.Tree{}, pinTree(t, c.node))
		for _, want := range c.want {
			if ok || !strings.Contains(res.Text, want) {
				t.Errorf("%s: ok=%v %s, want %q", name, ok, res.Text, want)
			}
		}
		// A refused copy gives its room back.
		if n := f.usage(t); n != 0 && name != "a sound on a video" {
			t.Errorf("%s: %d bytes still count against the tenant", name, n)
		}
	}
	// The run's own grant decides, as for a picture.
	f := clipFixture(t, "Surface", "Document")
	if res, ok := f.s.pinMedia(f.ctx, "tnt", fluid.Tree{}, pinTree(t, node("video", vol("h264-aac.mp4")))); ok || !strings.Contains(res.Text, "Read") {
		t.Errorf("without Read: ok=%v %s", ok, res.Text)
	}
}

func TestSnapshotNotices_AVideoWithoutAPoster(t *testing.T) {
	tr := pinTree(t, `{"id":"v","type":"video","src":{"file":"a.mp4"}}`, `{"id":"w","type":"video","src":{"file":"a.mp4"},"poster":{"file":"a.png"}}`, `{"id":"a","type":"audio","src":{"file":"a.mp3"}}`)
	// The page cannot send the core's notice itself.
	got, cut := snapshotNotices(tr, nil, []workspace.SnapshotNotice{{Node: "w", Kind: "image_failed"}, {Node: "w", Kind: "media_poster_missing"}})
	b, _ := json.Marshal(got)
	if cut || string(b) != `[{"kind":"image_failed","node":"w"},{"kind":"media_poster_missing","node":"v"}]` {
		t.Errorf("notices %s, cut %v", b, cut)
	}
}

// The page says which step's effects it did not play, on a node an earlier
// step drew too; a node nobody named is dropped.
func TestSnapshotNotices_EffectsSkipped(t *testing.T) {
	tr := pinTree(t, `{"id":"b","type":"button","text":"Go"}`)
	got, cut := snapshotNotices(tr, []snapshotAction{{kind: "tap", target: "b"}, {kind: "tap", target: "drawn"}, {kind: "key", target: "Enter"}},
		[]workspace.SnapshotNotice{{Node: "b", Kind: "effects_skipped"}, {Node: "drawn", Kind: "effects_skipped"}, {Node: "Enter", Kind: "effects_skipped"}, {Node: "other", Kind: "effects_skipped"}})
	b, _ := json.Marshal(got)
	if cut || string(b) != `[{"kind":"effects_skipped","node":"b"},{"kind":"effects_skipped","node":"drawn"}]` {
		t.Errorf("notices %s, cut %v", b, cut)
	}
}

func assetChunk(t *testing.T, d *Document, ctx context.Context, mt string, b []byte) string {
	t.Helper()
	doc, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Clips"}`)
	if r.IsError {
		t.Fatal(r.Text)
	}
	c, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"A clip","body":"How the pump starts"}`, doc["document_id"]))
	if r.IsError {
		t.Fatal(r.Text)
	}
	if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"set_asset","scope":"user","id":%q,"media_type":%q,"data":%q}`, c["id"], mt, base64.StdEncoding.EncodeToString(b))); r.IsError {
		t.Fatal(r.Text)
	}
	return asStr(c["id"])
}

// RFC IR ruling R4: a document's chunk may hold a clip, which a surface pins
// as it pins a picture.
func TestPinMedia_PinsAClipADocumentHolds(t *testing.T) {
	f := clipFixture(t)
	f.write(t, "owl.png", pngWithExif(t))
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(f.docs, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	src := func(id string) string { return `{"document":{"scope":"user","chunk_id":"` + id + `"}}` }
	video := assetChunk(t, f.s.Docs, f.ctx, "video/mp4", read("h264-aac.mp4"))
	sound := assetChunk(t, f.s.Docs, f.ctx, "audio/mpeg", read("tags.mp3"))
	vtt := assetChunk(t, f.s.Docs, f.ctx, "text/vtt", read("en.vtt"))
	lie := assetChunk(t, f.s.Docs, f.ctx, "video/webm", read("h264-aac.mp4"))
	picture := assetChunk(t, f.s.Docs, f.ctx, "image/png", read("owl.png"))

	next := pinTree(t, `{"id":"v","type":"video","src":`+src(video)+`,"captions":[{"src":`+src(vtt)+`,"lang":"en"}]}`, `{"id":"s","type":"audio","src":`+src(sound)+`}`,
		`{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"later","props":{"src":`+src(sound)+`}}]}}}`)
	f.mustPin(t, fluid.Tree{}, next)
	got := srcOf(t, next, "v", "src")
	if m, b := f.kept(t, got.Media); m.MediaType != "video/mp4" || got.DurationMS != m.DurationMS || bytes.Contains(b, []byte("SECRETPLACE")) {
		t.Errorf("the video is kept as %s of %d ms", m.MediaType, got.DurationMS)
	}
	if n := len(fluid.MediaRefs(next)); n != 3 {
		t.Errorf("%d files pinned, want the video, its captions and the sound once", n)
	}
	for name, node := range map[string]string{
		"not what its record says": `{"id":"v","type":"video","src":` + src(lie) + `}`,
		"a picture on a video":     `{"id":"v","type":"video","src":` + src(picture) + `}`,
		"a video on an image":      `{"id":"v","type":"image","src":` + src(video) + `}`,
	} {
		if res, ok := f.s.pinMedia(f.ctx, "tnt", fluid.Tree{}, pinTree(t, node)); ok || !strings.Contains(res.Text, "media_type_refused") {
			t.Errorf("%s: ok=%v %s", name, ok, res.Text)
		}
	}
}

// A chunk holding a clip is no picture: it is not sent to the vision model,
// and Markdown carries its caption alone.
func TestSetAsset_AClipIsNoPicture(t *testing.T) {
	f := clipFixture(t)
	d := f.s.Docs
	mp4, err := os.ReadFile(filepath.Join(f.docs, "h264-aac.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	id := assetChunk(t, d, f.ctx, "video/mp4", mp4)
	c, _ := docExec(t, d, f.ctx, `{"op":"get_chunk","scope":"user","id":"`+id+`"}`)
	if c["type"] != "video" || c["body"] != "How the pump starts" {
		t.Errorf("the chunk reads %v", c)
	}
	if list, err := d.ListUndescribedAssets(f.ctx, "user", 10); err != nil || len(list) != 0 {
		t.Errorf("to describe: %v %v", list, err)
	}
	if a, _ := docExec(t, d, f.ctx, `{"op":"get_asset","scope":"user","id":"`+id+`"}`); a["media_type"] != "video/mp4" || a["described"] != nil {
		t.Errorf("get_asset: %v", a)
	}
	// Retyped by hand, it is still none.
	for range 2 {
		_, r := docExec(t, d, f.ctx, `{"op":"export_md","scope":"user","id":"`+asStr(c["document_id"])+`"}`)
		if r.IsError || strings.Contains(r.Text, "base64") || !strings.Contains(r.Text, "How the pump starts") {
			t.Errorf("exported: %.300s", r.Text)
		}
		if _, r := docExec(t, d, f.ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":%v,"type":"image"}`, id, c["revision"])); r.IsError && !strings.Contains(r.Text, "revision") {
			t.Fatal(r.Text)
		}
	}
	for _, c := range []struct {
		mt   string
		size int
		want string
	}{{"text/vtt", 512<<10 + 1, "exceeds"}, {"audio/wav", MaxClipAssetBytes + 1, "exceeds"}, {"audio/wav", MaxClipAssetBytes, ""}, {"image/png", 8<<20 + 1, "exceeds"}, {"image/png", 8 << 20, ""}, {"image/svg+xml", 4, "unsupported"}, {"video/quicktime", 4, "unsupported"}} {
		_, r := docExec(t, d, f.ctx, fmt.Sprintf(`{"op":"set_asset","scope":"user","id":%q,"media_type":%q,"data":%q}`, id, c.mt, base64.StdEncoding.EncodeToString(make([]byte, c.size))))
		if r.IsError != (c.want != "") || !strings.Contains(r.Text, c.want) {
			t.Errorf("%s of %d bytes: %.200s", c.mt, c.size, r.Text)
		}
	}
}

// A restored surface names clips its tenant never got. A patch of something
// else keeps them; one that can read the file again pins it again.
func TestPinMedia_AShownClipThatIsGoneIsReadAgainOrKept(t *testing.T) {
	f := clipFixture(t)
	gone := strings.Repeat("d", 64)
	node := func(name string) string {
		return `{"id":"v","type":"video","src":{"volume":{"name":"docs","path":"` + name + `"},"media":"` + gone + `","duration_ms":1234}}`
	}
	lost := pinTree(t, node("nowhere.mp4"), `{"id":"t","type":"text","text":"x"}`)
	f.mustPin(t, pinTree(t, node("nowhere.mp4")), lost)
	if got := srcOf(t, lost, "v", "src"); got.Media != gone || got.DurationMS != 1234 {
		t.Errorf("a clip that cannot be read reads %+v", got)
	}
	back := pinTree(t, node("h264-aac.mp4"))
	f.mustPin(t, pinTree(t, node("h264-aac.mp4")), back)
	if got := srcOf(t, back, "v", "src"); got.Media == gone {
		t.Error("a clip that can be read again was not")
	}
}

// countingStages counts the copies a pin starts.
type countingStages struct {
	SurfaceMediaStore
	opened int
}

func (c *countingStages) SurfaceMediaStageOpen(ctx context.Context, tenantID string, size, maxTenantBytes int64) (string, error) {
	c.opened++
	return c.SurfaceMediaStore.SurfaceMediaStageOpen(ctx, tenantID, size, maxTenantBytes)
}

// A shown clip that is gone and no longer passes the check is copied once a
// command, however many nodes show it, and such copies count to the bound.
func TestPinMedia_AShownClipThatFailsIsReadOnce(t *testing.T) {
	f := clipFixture(t)
	mp4, err := os.ReadFile(filepath.Join(f.docs, "h264-aac.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	node := func(i int, file string) string {
		return fmt.Sprintf(`{"id":"v%d","type":"video","src":{"volume":{"name":"docs","path":%q},"media":%q,"duration_ms":5}}`, i, file, strings.Repeat("d", 64))
	}
	var one, many []string
	for i := range maxPinsPerCommand + 8 {
		file := fmt.Sprintf("bad%d.mp4", i)
		f.write(t, file, mp4[:len(mp4)/2])
		one, many = append(one, node(i, "bad0.mp4")), append(many, node(i, file))
	}
	for name, c := range map[string]struct {
		nodes []string
		want  int
	}{"one file": {one, 1}, "many files": {many, maxPinsPerCommand}} {
		n := &countingStages{SurfaceMediaStore: f.st}
		f.s.Media = n
		f.mustPin(t, pinTree(t, c.nodes...), pinTree(t, append(c.nodes, `{"id":"t","type":"text","text":"x"}`)...))
		if n.opened != c.want {
			t.Errorf("%s: %d copies, want %d", name, n.opened, c.want)
		}
	}
}

// A node that turns from a sound to a video must show a video.
func TestPinMedia_ASoundShownAsAVideoIsRefused(t *testing.T) {
	f := clipFixture(t)
	node := func(typ, src string) string { return `{"id":"n","type":"` + typ + `","src":` + src + `}` }
	held := func(file, typ string) string {
		tr := pinTree(t, node(typ, vol(file)))
		f.mustPin(t, fluid.Tree{}, tr)
		return string(fluid.FindNode(tr, "n").Props["src"])
	}
	sound := held("tags.mp3", "audio")
	parsed, _ := fluid.ParseSource(json.RawMessage(sound))
	for _, src := range []string{sound, `{"media":"` + parsed.Media + `"}`} {
		if res, ok := f.s.pinMedia(f.ctx, "tnt", pinTree(t, node("audio", src)), pinTree(t, node("video", src))); ok || !strings.Contains(res.Text, "takes a video") {
			t.Errorf("%s: ok=%v %s", src, ok, res.Text)
		}
	}
	// A video's sound may be played; it is not read again for that.
	video := held("h264-aac.mp4", "video")
	n := &countingStages{SurfaceMediaStore: f.st}
	f.s.Media = n
	f.mustPin(t, pinTree(t, node("video", video)), pinTree(t, node("audio", video)))
	if n.opened != 0 {
		t.Error("the video was read again")
	}
}
