package http

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IR §11: a sound node's file is served to be decoded whole, so each
// answer is a checked, short sound, with video off as well as on.

func soundSurface(t *testing.T, parked bool, edit func(*config.WorkspaceSurfaceMedia)) (*exposureFixture, string) {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "..", "fluid", "media", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	mp3 := read("tags.mp3")
	sha := mediaSHA(mp3)
	tree := `{"rev":1,"root":{"id":"s1","type":"screen","children":[
	  {"id":"live","type":"sound","src":{"file":"ding.mp3"}},
	  {"id":"lie","type":"sound","src":{"file":"lie.mp3"}},
	  {"id":"pin","type":"sound","src":{"media":"` + sha + `"}},
	  {"id":"bobs","type":"sound","visible_to":["user:bob"],"src":{"file":"bobs.mp3"}},
	  {"id":"a","type":"audio","src":{"file":"song.mp3"}}]}}`
	f := surfaceExposureOf(t, parked, tree, `{"from": "app", "wake": true}`)
	stageClip(t, f.st, "acme", "audio/mpeg", mp3)
	f.files = map[string][]byte{"ding.mp3": mp3, "lie.mp3": read("vp9-opus.webm"), "bobs.mp3": mp3, "song.mp3": mp3}
	srv := &Server{store: f.st}
	clipConfig(srv, func(m *config.WorkspaceSurfaceMedia) {
		m.Video = false
		if edit != nil {
			edit(m)
		}
	})
	f.fluid = srv.fluidSurface
	f.rebuild()
	return f, sha
}

func (f *exposureFixture) wantStatus(t *testing.T, path string, want int) {
	t.Helper()
	if w := f.as(alice, http.MethodGet, path, nil); w.Code != want {
		t.Errorf("%s: %d, want %d", path, w.Code, want)
	}
}

func TestFluidSurface_ServesSoundsWithVideoOff(t *testing.T) {
	f, sha := soundSurface(t, false, nil)
	for path, cache := range map[string]string{clipFilesBase + "ding.mp3?as=sound": "no-store", mediaBase + sha + "?as=sound": fluidMediaCacheControl} {
		w := f.as(alice, http.MethodGet, path, nil)
		if h := w.Header(); w.Code != http.StatusOK || h.Get("Content-Type") != "audio/mpeg" || h.Get("Cache-Control") != cache || h.Get("X-Content-Type-Options") != "nosniff" || w.Body.Len() == 0 {
			t.Errorf("%s: %d %v, %d bytes", path, w.Code, h, w.Body.Len())
		}
	}
	for _, path := range []string{
		"lie.mp3?as=sound",  // its bytes are another kind
		"song.mp3?as=sound", // an audio's, not a sound's
		"bobs.mp3?as=sound", // hidden from alice
		"ding.mp3",          // not as a clip: video is off
	} {
		f.wantStatus(t, clipFilesBase+path, http.StatusNotFound)
	}
}

func TestFluidSurface_SoundBoundsAndSwitch(t *testing.T) {
	off := false
	for name, edit := range map[string]func(*config.WorkspaceSurfaceMedia){
		"off":      func(m *config.WorkspaceSurfaceMedia) { m.Sounds = &off },
		"no media": func(m *config.WorkspaceSurfaceMedia) { m.Enabled = false },
		"small":    func(m *config.WorkspaceSurfaceMedia) { m.MaxSoundKB = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			f, sha := soundSurface(t, false, edit)
			f.wantStatus(t, clipFilesBase+"ding.mp3?as=sound", http.StatusNotFound)
			f.wantStatus(t, mediaBase+sha+"?as=sound", http.StatusNotFound)
		})
	}
}

// One pinned file may be a clip and a sound: asked for as a sound, it is held
// to a sound's bounds.
func TestFluidSurface_AClipAskedForAsASoundIsHeldToItsBounds(t *testing.T) {
	f, _ := soundSurface(t, false, func(m *config.WorkspaceSurfaceMedia) { m.Video = true })
	long := make([]byte, 2000)
	stage, err := store.NewSurfaceMediaStage(t.Context(), f.st, "acme", int64(len(long)), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if err := stage.Fill(bytes.NewReader(long)); err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Commit(store.SurfaceMedia{MediaType: "audio/mpeg", DurationMS: 3_600_000}); err != nil {
		t.Fatal(err)
	}
	src := `"src":{"media":"` + mediaSHA(long) + `"}`
	e, err := f.st.WorkspaceExposureGet(t.Context(), "acme", testExposureID)
	if err != nil {
		t.Fatal(err)
	}
	to := `{"rev":2,"root":{"id":"s1","type":"screen","children":[{"id":"a","type":"audio",` + src + `},{"id":"d","type":"sound",` + src + `}]}}`
	if ok, err := f.st.WorkspaceExposureSetTree(t.Context(), "acme", testExposureID, e.FluidTree, &to); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.wantStatus(t, mediaBase+mediaSHA(long), http.StatusOK)
	f.wantStatus(t, mediaBase+mediaSHA(long)+"?as=sound", http.StatusNotFound)
}

// Parked, a sound is the copy the park made, checked the same.
func TestFluidSurface_ParkedSoundIsTheCopy(t *testing.T) {
	f := newParkedFixture(t)
	from, to := parkedTree, `{"rev":4,"root":{"id":"s1","type":"screen","children":[
	  {"id":"d","type":"sound","src":{"file":"ding.mp3"}},{"id":"l","type":"sound","src":{"file":"lie.mp3"}}]}}`
	if ok, err := f.st.WorkspaceExposureSetTree(t.Context(), "acme", parkedID, &from, &to); err != nil || !ok {
		t.Fatal(ok, err)
	}
	mp3, err := os.ReadFile(filepath.Join("..", "..", "fluid", "media", "testdata", "tags.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.WorkspaceExposureAssetsPut(t.Context(), "acme", parkedID, []store.WorkspaceExposureAsset{
		{Path: "ding.mp3", SHA256: "aa", MediaType: "audio/mpeg", Bytes: mp3},
		{Path: "lie.mp3", SHA256: "bb", MediaType: "audio/mpeg", Bytes: []byte("no sound")}}); err != nil {
		t.Fatal(err)
	}
	clipConfig(f.srv, func(m *config.WorkspaceSurfaceMedia) { m.Video = false })
	if w := f.as(bob, http.MethodGet, parkedBase+fluidFilesPath+"ding.mp3?as=sound", nil); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "audio/mpeg" {
		t.Errorf("the copy: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if w := f.as(bob, http.MethodGet, parkedBase+fluidFilesPath+"lie.mp3?as=sound", nil); w.Code != http.StatusNotFound {
		t.Errorf("a copy that is no sound: %d, want 404", w.Code)
	}
	if len(f.fileReads) != 0 {
		t.Errorf("the workspace was read: %v", f.fileReads)
	}
}
