package builtin

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// Lottie animations a surface shows (RFC IR §4.9): what is pinned is what
// the check built, not the file.

func lottieTree(t *testing.T, src string) fluid.Tree {
	t.Helper()
	return pinTree(t, `{"id":"l","type":"lottie","src":`+src+`}`)
}

func ballJSON(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "fluid", "media", "testdata", "ball.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPinMedia_PinsWhatWasBuiltOfALottie(t *testing.T) {
	f := clipFixture(t)
	f.s.Config.Media.Video = false
	f.write(t, "ball.json", ballJSON(t))
	next := lottieTree(t, vol("ball.json"))
	f.mustPin(t, fluid.Tree{}, next)
	m, b := f.kept(t, srcOf(t, next, "l", "src").Media)
	if m.MediaType != "application/json" || m.Width != 100 || m.SHA256 != shaOf(b) {
		t.Errorf("kept %+v", m)
	}
	if bytes.Contains(b, []byte("fl-dialog")) || !bytes.Contains(b, []byte(`"cm":"jump"`)) {
		t.Errorf("the file was kept as it came: %s", b)
	}
	bare := `{"media":"` + m.SHA256 + `"}`
	f.mustPin(t, fluid.Tree{}, lottieTree(t, bare))
	// Its bytes are nothing any other node shows.
	for _, node := range []string{`{"id":"i","type":"image","src":` + bare + `}`, `{"id":"d","type":"sound","src":` + bare + `}`} {
		if res, ok := f.s.pinMedia(f.ctx, "tnt", fluid.Tree{}, pinTree(t, node)); ok || !strings.Contains(res.Text, "media_type_refused") {
			t.Errorf("%s: ok=%v %s", node, ok, res.Text)
		}
	}
}

func TestPinMedia_RefusesALottieItCannotDraw(t *testing.T) {
	for name, c := range map[string]struct {
		file string
		body []byte
		want string
	}{
		"an expression":  {"x.json", bytes.Replace(ballJSON(t), []byte(`"ix":11`), []byte(`"x":"alert(1)"`), 1), "an expression"},
		"another JSON":   {"x.json", []byte(`{"a":1}`), "media_type_refused"},
		"another name":   {"x.txt", ballJSON(t), "media_type_refused"},
		"too large":      {"x.json", make([]byte, 2<<20+1), "2097152"},
		"no zip archive": {"x.lottie", []byte("PK\x03\x04 and no more"), "media_malformed"},
	} {
		f := clipFixture(t)
		f.write(t, c.file, c.body)
		if res, ok := f.s.pinMedia(f.ctx, "tnt", fluid.Tree{}, lottieTree(t, vol(c.file))); ok || !strings.Contains(res.Text, c.want) {
			t.Errorf("%s: ok=%v %s, want %q", name, ok, res.Text, c.want)
		}
		if n := f.usage(t); n != 0 {
			t.Errorf("%s: %d bytes were kept", name, n)
		}
	}
}

func TestSetAsset_TakesALottieAndNoOtherJSON(t *testing.T) {
	d := &Document{}
	in := docInput{MediaType: "application/json", Data: base64.StdEncoding.EncodeToString(ballJSON(t))}
	if a, res, ok := d.readAssetInput(t.Context(), in); !ok || a.kind != "animation" {
		t.Errorf("a Lottie: %q %s", a.kind, res.Text)
	}
	in.Data = base64.StdEncoding.EncodeToString([]byte(`{"a":1}`))
	if _, res, ok := d.readAssetInput(t.Context(), in); ok || !strings.Contains(res.Text, "not a Lottie animation") {
		t.Errorf("another JSON file: ok=%v %s", ok, res.Text)
	}
}

// A snapshot gets the player and the animations its tree shows, rebuilt;
// what is not one is left out, and a tree with none gets no player.
func TestSurfaceSnapshot_BundlesTheLottiesShown(t *testing.T) {
	f := newPinFixture(t)
	_, clean, err := media.CheckLottie(ballJSON(t))
	if err != nil {
		t.Fatal(err)
	}
	put := func(tenant, ct string, b []byte) string {
		m := store.SurfaceMedia{TenantID: tenant, SHA256: shaOf(b), MediaType: ct, Size: int64(len(b)), Data: b}
		if _, err := f.st.SurfaceMediaPut(t.Context(), m, 1<<30); err != nil {
			t.Fatal(err)
		}
		return m.SHA256
	}
	shown, pic, foreign := put("tnt", media.TypeLottie, clean), put("tnt", "image/png", testPNG(t)), put("other", media.TypeLottie, append(clean, ' '))
	f.s.Store = f.st.(SurfaceStore)
	bundle := func(children ...string) map[string]workspace.SnapshotFile {
		b := workspace.SnapshotBundle{Files: map[string]workspace.SnapshotFile{}}
		f.s.bundleLotties(t.Context(), store.WorkspaceRow{TenantID: "tnt"}, pinTree(t, children...), b, 1<<20)
		return b.Files
	}
	node := func(id, sha string) string {
		return `{"id":"` + id + `","type":"lottie","src":{"media":"` + sha + `"}}`
	}
	got := bundle(node("a", shown), node("p", pic), node("o", foreign))
	if len(got) != 2 || !bytes.Equal(got[snapshotEntry+"_fluid/media/"+shown].Body, clean) || len(got[snapshotEntry+"_fluid/lottie/"+shell.LottiePlayer].Body) == 0 {
		t.Errorf("bundled %d files, want the player and the one animation", len(got))
	}
	if got := bundle(`{"id":"t","type":"text","text":"x"}`); len(got) != 0 {
		t.Errorf("a tree with no lottie got %d files", len(got))
	}
}
