package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// RFC IR §4.2, §10: a tree's store sources are pinned when the tree
// arrives, read with the run's own authority, checked, kept once per tenant
// and named in the stored tree by their hash.

// pinFixture is a Surface whose pins read a "docs" volume and the run's
// Document scopes, and keep media in an in-memory store.
type pinFixture struct {
	s    *Surface
	st   store.Store
	d    *Document
	ctx  context.Context
	docs string
}

func newPinFixture(t *testing.T, toolset ...string) *pinFixture {
	t.Helper()
	d, ctx, st := documentFixture(t)
	if len(toolset) == 0 {
		toolset = []string{"Surface", "Read", "Document"}
	}
	ctx, docs, _ := volumeDocCtx(t, ctx, toolset)
	s := &Surface{Config: config.WorkspaceSurfaceConfig{Enabled: true, Media: config.WorkspaceSurfaceMedia{Enabled: true}},
		Docs: d, Media: st}
	return &pinFixture{s: s, st: st, d: d, ctx: ctx, docs: docs}
}

// tree parses a tree whose root holds the given children.
func pinTree(t *testing.T, children ...string) fluid.Tree {
	t.Helper()
	tr, err := fluid.ParseTree([]byte(`{"rev":1,"root":{"id":"r","type":"stack","children":[` + strings.Join(children, ",") + `]}}`))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// srcOf is the source a node of t holds under key.
func srcOf(t *testing.T, tr fluid.Tree, id, key string) fluid.Source {
	t.Helper()
	n := fluid.FindNode(tr, id)
	if n == nil {
		t.Fatalf("no node %q", id)
	}
	src, ok := fluid.ParseSource(n.Props[key])
	if !ok {
		t.Fatalf("node %q %s does not parse: %s", id, key, n.Props[key])
	}
	return src
}

func (f *pinFixture) pin(t *testing.T, cur, next fluid.Tree) tools.Result {
	t.Helper()
	res, _ := f.s.pinMedia(f.ctx, "tnt", cur, next)
	return res
}

func (f *pinFixture) mustPin(t *testing.T, cur, next fluid.Tree) {
	t.Helper()
	if res, ok := f.s.pinMedia(f.ctx, "tnt", cur, next); !ok {
		t.Fatalf("pin refused: %s", res.Text)
	}
}

// pngWithExif is a PNG carrying an eXIf chunk the checker strips, so the
// pinned bytes differ from the file's.
func pngWithExif(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 3, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	raw := b.Bytes()
	// Insert an eXIf chunk after IHDR (8-byte signature + 25-byte IHDR).
	exif := []byte("MM\x00\x2a\x00\x00\x00\x08\x00\x00")
	chunk := pngChunk("eXIf", exif)
	out := append([]byte{}, raw[:33]...)
	out = append(out, chunk...)
	return append(out, raw[33:]...)
}

func pngChunk(typ string, data []byte) []byte {
	var b bytes.Buffer
	n := len(data)
	b.Write([]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)})
	b.WriteString(typ)
	b.Write(data)
	crc := crc32.ChecksumIEEE(append([]byte(typ), data...))
	b.Write([]byte{byte(crc >> 24), byte(crc >> 16), byte(crc >> 8), byte(crc)})
	return b.Bytes()
}

func TestSurfacePin_VolumePictureIsPinnedStrippedAndNamedByHash(t *testing.T) {
	f := newPinFixture(t)
	pic := pngWithExif(t)
	if err := os.WriteFile(filepath.Join(f.docs, "owl.png"), pic, 0o600); err != nil {
		t.Fatal(err)
	}
	next := pinTree(t, `{"id":"a","type":"image","alt":"owl","src":{"volume":{"name":"docs","path":"owl.png"}}}`)
	f.mustPin(t, fluid.Tree{}, next)
	src := srcOf(t, next, "a", "src")
	if src.Kind != fluid.SourceVolume || !fluid.IsMediaSHA256(src.Media) {
		t.Fatalf("pinned source = %+v", src)
	}
	m, err := f.st.SurfaceMediaGet(context.Background(), "tnt", src.Media)
	if err != nil {
		t.Fatal(err)
	}
	if m.MediaType != "image/png" || m.Width != 3 || m.Height != 2 || bytes.Contains(m.Data, []byte("eXIf")) {
		t.Errorf("kept %s %dx%d, eXIf kept: %v", m.MediaType, m.Width, m.Height, bytes.Contains(m.Data, []byte("eXIf")))
	}
	if src.Media == shaOf(pic) || src.Media != shaOf(m.Data) {
		t.Errorf("the hash is not that of the stripped bytes")
	}
}

// A hash the agent wrote beside a store source is never trusted: the pin
// reads the source and writes the hash of what it read.
func TestSurfacePin_AgentWrittenHashBesideASourceIsReplaced(t *testing.T) {
	f := newPinFixture(t)
	forged := strings.Repeat("f", 64)
	next := pinTree(t, `{"id":"a","type":"image","src":{"volume":{"name":"docs","path":"logo.png"},"media":"`+forged+`"}}`)
	f.mustPin(t, fluid.Tree{}, next)
	if got := srcOf(t, next, "a", "src").Media; got == forged || !fluid.IsMediaSHA256(got) {
		t.Fatalf("media = %q, want the hash of logo.png", got)
	}
}

// A source the current tree already pinned keeps its hash and is not read
// again: the surface keeps what it pinned, even after the file goes.
func TestSurfacePin_AlreadyPinnedSourceIsNotReadAgain(t *testing.T) {
	f := newPinFixture(t)
	first := pinTree(t, `{"id":"a","type":"image","src":{"volume":{"name":"docs","path":"logo.png"}}}`)
	f.mustPin(t, fluid.Tree{}, first)
	sha := srcOf(t, first, "a", "src").Media
	if err := os.Remove(filepath.Join(f.docs, "logo.png")); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(fluid.FindNode(first, "a"))
	next := pinTree(t, `{"id":"b","type":"text","text":"x"}`, string(b))
	f.mustPin(t, first, next)
	if got := srcOf(t, next, "a", "src").Media; got != sha {
		t.Errorf("media = %q, want the first pin's %q", got, sha)
	}
}

func TestSurfacePin_RefusesWhatTheRunMayNotShow(t *testing.T) {
	cases := []struct {
		name, node, want string
		tools            []string
		off              bool
		write            map[string][]byte
	}{
		{name: "no Read grant", node: `{"volume":{"name":"docs","path":"logo.png"}}`, want: "Read", tools: []string{"Surface", "Document"}},
		{name: "a volume not bound", node: `{"volume":{"name":"other","path":"logo.png"}}`, want: "media_unavailable"},
		{name: "a missing file", node: `{"volume":{"name":"docs","path":"nope.png"}}`, want: "media_unavailable"},
		{name: "not a picture name", node: `{"volume":{"name":"docs","path":"notes.txt"}}`, want: "media_type_refused"},
		{name: "a name that lies", node: `{"volume":{"name":"docs","path":"fake.jpg"}}`, want: "media_type_refused",
			write: map[string][]byte{"fake.jpg": nil}},
		{name: "not a picture at all", node: `{"volume":{"name":"docs","path":"text.png"}}`, want: "media_type_refused",
			write: map[string][]byte{"text.png": []byte("just text")}},
		{name: "media off", node: `{"volume":{"name":"docs","path":"logo.png"}}`, want: "media_off", off: true},
		{name: "an unknown bare hash", node: `{"media":"` + strings.Repeat("e", 64) + `"}`, want: "media_unknown"},
		{name: "no Document grant", node: `{"document":{"scope":"user","chunk_id":"c1"}}`, want: "Document", tools: []string{"Surface", "Read"}},
		{name: "no such chunk", node: `{"document":{"scope":"user","chunk_id":"nochunk"}}`, want: "no such chunk"},
		{name: "an empty inbox", node: `{"inbox":"att/a.png"}`, want: "media_unavailable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newPinFixture(t, c.tools...)
			for name, b := range c.write {
				if b == nil {
					b = testPNG(t)
				}
				if err := os.WriteFile(filepath.Join(f.docs, name), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f.s.Config.Media.Enabled = !c.off
			res := f.pin(t, fluid.Tree{}, pinTree(t, `{"id":"a","type":"image","src":`+c.node+`}`))
			if !res.IsError || !strings.Contains(res.Text, c.want) {
				t.Errorf("got %q, want a refusal naming %q", res.Text, c.want)
			}
		})
	}
}

func TestSurfacePin_DocumentAssetIsPinned(t *testing.T) {
	f := newPinFixture(t)
	out, res := docExec(t, f.d, f.ctx, `{"op":"create_document","scope":"user","title":"Album"}`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	chunk, res := docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"owl","type":"image"}`, out["document_id"]))
	if res.IsError {
		t.Fatal(res.Text)
	}
	id := chunk["id"].(string)
	pic := testPNG(t)
	if _, res := docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"set_asset","scope":"user","id":%q,"media_type":"image/png","data":%q}`,
		id, base64.StdEncoding.EncodeToString(pic))); res.IsError {
		t.Fatal(res.Text)
	}
	next := pinTree(t, `{"id":"a","type":"image","src":{"document":{"scope":"user","chunk_id":"`+id+`"}}}`)
	f.mustPin(t, fluid.Tree{}, next)
	if got := srcOf(t, next, "a", "src").Media; got != shaOf(pic) {
		t.Errorf("media = %q, want the asset's hash", got)
	}
}

// A prepared reaction's image is pinned with the tree: the HTTP intake
// applies it later with no run's authority to read anything.
func TestSurfacePin_PreparedReactionSourcesArePinned(t *testing.T) {
	f := newPinFixture(t)
	next := pinTree(t, `{"id":"b","type":"button","label":"Go","on":{"press":{"event":"go","then":[
		{"op":"replace","id":"b","node":{"id":"b","type":"image","src":{"volume":{"name":"docs","path":"logo.png"}}}},
		{"op":"update","id":"x","props":{"poster":{"volume":{"name":"docs","path":"logo.png"}}}}]}}}`)
	f.mustPin(t, fluid.Tree{}, next)
	refs := fluid.MediaRefs(next)
	if len(refs) != 1 || refs[0] != shaOf(testPNG(t)) {
		t.Fatalf("refs = %v, want logo.png's hash once", refs)
	}
	then := fluid.FindNode(next, "b").On["press"].Then
	for i, op := range then {
		props := op.Props
		key := "poster"
		if op.Node != nil {
			props, key = op.Node.Props, "src"
		}
		if src, ok := fluid.ParseSource(props[key]); !ok || src.Media != refs[0] {
			t.Errorf("then[%d] %s = %s, not pinned", i, key, props[key])
		}
	}
}

// One command reads each source once, and at most maxPinsPerCommand of
// them.
func TestSurfacePin_BoundsTheSourcesOneCommandReads(t *testing.T) {
	f := newPinFixture(t)
	var nodes []string
	for i := range maxPinsPerCommand + 1 {
		name := fmt.Sprintf("p%d.png", i)
		img := image.NewRGBA(image.Rect(0, 0, i+1, 1))
		var b bytes.Buffer
		_ = png.Encode(&b, img)
		if err := os.WriteFile(filepath.Join(f.docs, name), b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, fmt.Sprintf(`{"id":"n%d","type":"image","src":{"volume":{"name":"docs","path":%q}}}`, i, name))
	}
	res := f.pin(t, fluid.Tree{}, pinTree(t, nodes...))
	if !res.IsError || !strings.Contains(res.Text, "media_too_many") {
		t.Fatalf("%d sources: %s", len(nodes), res.Text)
	}
	// The same file named many times is one read.
	var same []string
	for i := range maxPinsPerCommand + 5 {
		same = append(same, fmt.Sprintf(`{"id":"s%d","type":"image","src":{"volume":{"name":"docs","path":"logo.png"}}}`, i))
	}
	f.mustPin(t, fluid.Tree{}, pinTree(t, same...))
}

// End to end through the tool: open pins and records what the surface
// refers to, so nothing it shows is collected; close drops the refs.
func TestSurface_OpenPinsAndCloseReleasesMedia(t *testing.T) {
	f := newFluidFixture(t)
	f.surface.Config.Media.Enabled = true
	f.surface.Media = f.st
	// The run's own id stays (the workspace is its), with a "docs" volume
	// bound and Read granted.
	docs := t.TempDir()
	if err := os.WriteFile(filepath.Join(docs, "logo.png"), testPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := tools.UpdateRunPolicy(f.runCtx(t, "alice", "", wsSurface), func(p *tools.RunPolicy) {
		p.Tools = []string{"Workspace", "Surface", "Read"}
		p.Volumes = tools.VolumePolicyValue{Active: true, Bindings: []tools.VolumeBinding{{Name: "docs", Root: docs, Default: true}}}
	})
	f.mustOK(t, ctx, `{"op":"open","name":"gallery"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"gallery","tree":{"id":"r","type":"stack","children":[
		{"id":"a","type":"image","alt":"logo","src":{"volume":{"name":"docs","path":"logo.png"}}}]}}`)
	tr, _ := f.storedTree(t, ctx, "gallery")
	sha := fluid.PictureMedia(tr)
	if len(sha) != 1 {
		t.Fatalf("the stored tree shows %v", sha)
	}
	later := time.Now().Add(48 * time.Hour)
	if n, _, err := f.st.SurfaceMediaCollect(context.Background(), later, 100); err != nil || n != 0 {
		t.Fatalf("an open surface's media was collected: %d %v", n, err)
	}
	f.surfaceOK(t, ctx, `{"op":"close","workspace":"gallery"}`)
	if n, _, err := f.st.SurfaceMediaCollect(context.Background(), later, 100); err != nil || n != 1 {
		t.Fatalf("after close: collected %d %v, want 1", n, err)
	}
}

// A snapshot's bundle carries the pinned pictures the tree shows, read in
// the workspace's own tenant, at the path the page loads them from; a
// non-picture and another tenant's file are left out.
func TestSurfaceSnapshot_BundlesThePinnedPicturesShown(t *testing.T) {
	f := newPinFixture(t)
	pic := testPNG(t)
	put := func(tenant, ct string, b []byte) string {
		m := store.SurfaceMedia{TenantID: tenant, SHA256: shaOf(b), MediaType: ct, Size: int64(len(b)), Data: b}
		if _, err := f.st.SurfaceMediaPut(context.Background(), m, 1<<30); err != nil {
			t.Fatal(err)
		}
		return m.SHA256
	}
	shown := put("tnt", "image/png", pic)
	video := put("tnt", "video/mp4", []byte("not a picture"))
	foreign := put("other", "image/png", []byte("another tenant's"))
	f.s.Store = f.st.(SurfaceStore)
	tr := pinTree(t,
		`{"id":"a","type":"image","src":{"media":"`+shown+`"}}`,
		`{"id":"v","type":"image","src":{"media":"`+video+`"}}`,
		`{"id":"o","type":"image","src":{"media":"`+foreign+`"}}`)
	b := workspace.SnapshotBundle{Files: map[string]workspace.SnapshotFile{}}
	room := f.s.bundleMedia(context.Background(), store.WorkspaceRow{TenantID: "tnt"}, tr, b, 1<<20)
	got, ok := b.Files[snapshotEntry+"_fluid/media/"+shown]
	if !ok || !bytes.Equal(got.Body, pic) || got.Headers["Content-Type"] != "image/png" {
		t.Fatalf("the shown picture is not bundled: %v", ok)
	}
	if len(b.Files) != 1 {
		t.Errorf("bundled %d files, want only the shown picture", len(b.Files))
	}
	if room != 1<<20-int64(len(pic)) {
		t.Errorf("room left %d", room)
	}
}

// A kept source whose media the tenant no longer holds (a restored
// surface, or one collected) is read and pinned again, so the refs the
// write records never name nothing.
func TestSurfacePin_KeptSourceWhoseMediaIsGoneIsPinnedAgain(t *testing.T) {
	f := newPinFixture(t)
	first := pinTree(t, `{"id":"a","type":"image","src":{"volume":{"name":"docs","path":"logo.png"}}}`)
	f.mustPin(t, fluid.Tree{}, first)
	sha := srcOf(t, first, "a", "src").Media
	// Nothing refers to it, so the collector takes it.
	if n, _, err := f.st.SurfaceMediaCollect(context.Background(), time.Now().Add(48*time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("collect = %d %v", n, err)
	}
	b, _ := json.Marshal(fluid.FindNode(first, "a"))
	next := pinTree(t, string(b))
	f.mustPin(t, first, next)
	if got := srcOf(t, next, "a", "src").Media; got != sha {
		t.Fatalf("media = %q, want %q again", got, sha)
	}
	if _, err := f.st.SurfaceMediaGet(context.Background(), "tnt", sha); err != nil {
		t.Errorf("the source was not pinned again: %v", err)
	}
}

// A deleted document's picture is not shown: the chunk is read as the
// Document tool reads it before its asset is.
func TestSurfacePin_DeletedDocumentsAssetIsRefused(t *testing.T) {
	f := newPinFixture(t)
	out, res := docExec(t, f.d, f.ctx, `{"op":"create_document","scope":"user","title":"Album"}`)
	if res.IsError {
		t.Fatal(res.Text)
	}
	docID := out["document_id"].(string)
	chunk, res := docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"owl","type":"image"}`, docID))
	if res.IsError {
		t.Fatal(res.Text)
	}
	id := chunk["id"].(string)
	if _, res := docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"set_asset","scope":"user","id":%q,"media_type":"image/png","data":%q}`,
		id, base64.StdEncoding.EncodeToString(testPNG(t)))); res.IsError {
		t.Fatal(res.Text)
	}
	if _, res := docExec(t, f.d, f.ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, docID)); res.IsError {
		t.Fatal(res.Text)
	}
	res = f.pin(t, fluid.Tree{}, pinTree(t, `{"id":"a","type":"image","src":{"document":{"scope":"user","chunk_id":"`+id+`"}}}`))
	if !res.IsError {
		t.Fatal("a deleted document's picture was pinned")
	}
}

// With snapshots off, a given tree is refused before its pictures are read
// or kept.
func TestSurfaceSnapshot_OffPinsNothing(t *testing.T) {
	f := newFluidFixture(t)
	f.surface.Config.Media.Enabled = true
	f.surface.Media = f.st
	docs := t.TempDir()
	if err := os.WriteFile(filepath.Join(docs, "logo.png"), testPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := tools.UpdateRunPolicy(f.runCtx(t, "alice", "", wsSurface), func(p *tools.RunPolicy) {
		p.Tools = []string{"Workspace", "Surface", "Read"}
		p.Volumes = tools.VolumePolicyValue{Active: true, Bindings: []tools.VolumeBinding{{Name: "docs", Root: docs, Default: true}}}
	})
	f.mustOK(t, ctx, `{"op":"open","name":"shots"}`)
	res := f.surfaceCall(t, ctx, `{"op":"snapshot","workspace":"shots","tree":{"id":"r","type":"stack","children":[
		{"id":"a","type":"image","src":{"volume":{"name":"docs","path":"logo.png"}}}]}}`)
	if !res.IsError || !strings.Contains(res.Text, "snapshot_off") {
		t.Fatalf("got %s", res.Text)
	}
	if n, _ := f.st.SurfaceMediaUsage(context.Background(), "acme"); n != 0 {
		t.Errorf("a refused snapshot kept %d bytes of media", n)
	}
}

// RFC IR §4.11: a restored surface may show a bare hash the target never
// got. Its next write keeps it (it draws missing, as it already did) rather
// than being refused for good, and records no ref to it; a new bare hash
// the tenant lacks is still refused.
func TestSurfacePin_AShownHashTheTenantLacksStaysWithoutARef(t *testing.T) {
	f := newPinFixture(t)
	ctx := context.Background()
	lost := strings.Repeat("d", 64)
	cur := pinTree(t, `{"id":"a","type":"image","src":{"media":"`+lost+`"}}`)
	next := pinTree(t, `{"id":"a","type":"image","src":{"media":"`+lost+`"}}`, `{"id":"b","type":"image","src":{"volume":{"name":"docs","path":"logo.png"}}}`)
	f.mustPin(t, cur, next)
	if res := f.pin(t, fluid.Tree{}, pinTree(t, `{"id":"a","type":"image","src":{"media":"`+lost+`"}}`)); !res.IsError {
		t.Fatal("a new bare hash the tenant lacks was taken")
	}

	// The write records a ref to the pinned picture only.
	if _, err := f.st.WorkspaceCreate(ctx, store.WorkspaceRow{ID: "ws1", TenantID: "tnt", UserID: "u1", Name: "w", WorkerID: "wk", OwnerRunID: "r"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.WorkspaceExposureCreate(ctx, store.WorkspaceExposure{ID: "xp1", TenantID: "tnt", UserID: "u1", WorkspaceID: "ws1",
		Port: 8790, Title: "t", Kind: store.WorkspaceExposurePage}, 4); err != nil {
		t.Fatal(err)
	}
	f.s.Store = f.st.(SurfaceStore)
	b, _ := json.Marshal(next.Root)
	if ok, err := f.s.setTree(ctx, "tnt", "xp1", nil, cur, next, string(b)); err != nil || !ok {
		t.Fatalf("setTree = %v, %v", ok, err)
	}
	pinned := srcOf(t, next, "b", "src").Media
	if n, _, err := f.st.SurfaceMediaCollect(ctx, time.Now().Add(48*time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("the pinned picture is not referenced: collected %d %v", n, err)
	}
	if _, err := f.st.SurfaceMediaGet(ctx, "tnt", pinned); err != nil {
		t.Fatal(err)
	}

	// A hash the tenant lacks that the current tree did not show (a picture
	// pinned for this write and released before it) refuses the write.
	fresh := pinTree(t, `{"id":"z","type":"image","src":{"media":"`+strings.Repeat("e", 64)+`"}}`)
	fb, _ := json.Marshal(fresh.Root)
	from := string(b)
	if ok, err := f.s.setTree(ctx, "tnt", "xp1", &from, next, fresh, string(fb)); err == nil && ok {
		t.Fatal("a write naming a picture the tenant lacks, not shown before, was taken")
	}
}

// Video and audio wait for the operator's own switch; a node already shown
// outlives its being turned off, and one only a prepared reaction would put
// is held to it too (RFC IR §12).
func TestPinMedia_ClipsNeedTheVideoSwitch(t *testing.T) {
	video := `{"id":"v","type":"video","src":{"file":"a.mp4"}}`
	inThen := `{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"replace","id":"b","node":{"id":"b","type":"audio","src":{"file":"a.mp3"}}}]}}}`
	for _, c := range []struct {
		name           string
		enabled, video bool
		cur, next      []string
		refused        bool
	}{
		{"on", true, true, nil, []string{video, inThen}, false},
		{"video off", true, false, nil, []string{video}, true},
		{"media off", false, true, nil, []string{video}, true},
		{"video off, in a reaction", true, false, nil, []string{inThen}, true},
		{"video off, already shown", true, false, []string{video}, []string{video, `{"id":"t","type":"text","text":"x"}`}, false},
	} {
		f := newPinFixture(t)
		f.s.Config.Media.Enabled, f.s.Config.Media.Video = c.enabled, c.video
		res, ok := f.s.pinMedia(f.ctx, "tnt", pinTree(t, c.cur...), pinTree(t, c.next...))
		if ok == c.refused || (c.refused && !strings.Contains(res.Text, "media_video_off")) {
			t.Errorf("%s: ok=%v %s", c.name, ok, res.Text)
		}
	}
}

// Until clips are pinned, a tree names none of the store's, wherever it
// holds the source, and never a length of its own; the poster is a picture
// and is pinned as one.
func TestPinMedia_RefusesAClipFromTheStore(t *testing.T) {
	sha := strings.Repeat("a", 64)
	store := `{"volume":{"name":"docs","path":"a.mp4"}}`
	for _, node := range []string{
		`{"id":"v","type":"video","src":` + store + `}`,
		`{"id":"v","type":"video","src":{"media":"` + sha + `"}}`,
		`{"id":"v","type":"video","sources":[{"src":{"file":"a.mp4"}},{"src":` + store + `}]}`,
		`{"id":"v","type":"video","src":{"file":"a.mp4"},"captions":[{"src":{"inbox":"a.vtt"},"lang":"en"}]}`,
		`{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"v","props":{"sources":[{"src":` + store + `}]}}]}}}`,
		`{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"v","props":{"src":{"media":"` + sha + `","duration_ms":5}}}]}}}`,
		// An update of a clip's src, and a clip only a reaction set by a
		// reaction would put.
		`{"id":"v","type":"video","src":{"file":"a.mp4"},"on":{"ended":{"event":"e","then":[{"op":"update","id":"v","props":{"src":{"volume":{"name":"docs","path":"owl.png"}}}}]}}}`,
		`{"id":"b","type":"button","label":"x","on":{"press":{"event":"go","then":[{"op":"update","id":"b","props":{"on":{"press":{"event":"go","then":[{"op":"insert","parent":"r","node":{"id":"v","type":"video","src":{"media":"` + sha + `"}}}]}}}}]}}}`,
	} {
		f := newPinFixture(t)
		f.s.Config.Media.Video = true
		want := "from a workspace file only"
		if strings.Contains(node, "duration_ms") {
			want = "duration_ms is the core's to write"
		}
		if res, ok := f.s.pinMedia(f.ctx, "tnt", fluid.Tree{}, pinTree(t, node)); ok || !strings.Contains(res.Text, want) {
			t.Errorf("%s: ok=%v %s, want %q", node, ok, res.Text, want)
		}
	}
}

// A pinned clip the surface already holds (a restored one's) never stops a
// later patch, whether or not the tenant still has it.
func TestPinMedia_KeepsAClipTheTreeAlreadyHolds(t *testing.T) {
	f := newPinFixture(t)
	f.s.Config.Media.Video = true
	sha := strings.Repeat("a", 64)
	for _, src := range []string{`{"media":"` + sha + `","duration_ms":5}`, `{"volume":{"name":"docs","path":"a.mp4"},"media":"` + sha + `","duration_ms":5}`} {
		v := `{"id":"v","type":"video","src":` + src + `}`
		if res, ok := f.s.pinMedia(f.ctx, "tnt", pinTree(t, v), pinTree(t, v, `{"id":"t","type":"text","text":"x"}`)); !ok {
			t.Errorf("%s: %s", src, res.Text)
		}
	}
}
