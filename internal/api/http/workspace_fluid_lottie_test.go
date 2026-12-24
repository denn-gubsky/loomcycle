package http

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IR §4.9: the page is only ever given what the check built.

func lottieFile(t *testing.T) (raw, clean []byte) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "fluid", "media", "testdata", "ball.json"))
	if err == nil {
		_, clean, err = media.CheckLottie(raw)
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw, clean
}

func TestFluidSurface_ServesLottiesAsBuilt(t *testing.T) {
	raw, clean := lottieFile(t)
	sha := mediaSHA(clean)
	f := surfaceExposureOf(t, false, `{"rev":1,"root":{"id":"s1","type":"screen","children":[
	  {"id":"live","type":"lottie","src":{"file":"ball.json"}},
	  {"id":"lie","type":"lottie","src":{"file":"lie.json"}},
	  {"id":"bobs","type":"lottie","visible_to":["user:bob"],"src":{"file":"bobs.json"}},
	  {"id":"pin","type":"lottie","src":{"media":"`+sha+`"}}]}}`, `{"from": "app", "wake": true}`)
	if _, err := f.st.SurfaceMediaPut(t.Context(), store.SurfaceMedia{TenantID: "acme", SHA256: sha, MediaType: media.TypeLottie, Size: int64(len(clean)), Data: clean}, 1<<30); err != nil {
		t.Fatal(err)
	}
	f.files = map[string][]byte{"ball.json": raw, "lie.json": []byte(`{"secret":1}`), "bobs.json": raw, "other.json": raw}
	srv := &Server{store: f.st}
	clipConfig(srv, func(m *config.WorkspaceSurfaceMedia) { m.Video = false })
	f.fluid = srv.fluidSurface
	f.rebuild()
	for path, cache := range map[string]string{clipFilesBase + "ball.json": "no-store", mediaBase + sha: fluidMediaCacheControl} {
		w := f.as(alice, http.MethodGet, path, nil)
		if h := w.Header(); w.Code != http.StatusOK || h.Get("Content-Type") != "application/json" || h.Get("Cache-Control") != cache || h.Get("X-Content-Type-Options") != "nosniff" || !bytes.Equal(w.Body.Bytes(), clean) {
			t.Errorf("%s: %d %v, %d bytes", path, w.Code, h, w.Body.Len())
		}
	}
	for _, name := range []string{"lie.json", "bobs.json", "other.json"} {
		f.wantStatus(t, clipFilesBase+name, http.StatusNotFound)
	}
	player := strings.TrimSuffix(clipFilesBase, fluidFilesPath) + fluidLottiePath
	w := f.as(alice, http.MethodGet, player+shell.LottiePlayer, nil)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") || w.Header().Get("Cache-Control") != shell.FontCacheControl || w.Body.Len() < 100_000 {
		t.Errorf("the player: %d %v, %d bytes", w.Code, w.Header(), w.Body.Len())
	}
	f.wantStatus(t, player+"other.js", http.StatusNotFound)
}

// Parked, an animation is the copy the park made, checked the same.
func TestFluidSurface_ParkedLottieIsTheCopy(t *testing.T) {
	raw, clean := lottieFile(t)
	f := newParkedFixture(t)
	from, to := parkedTree, `{"rev":4,"root":{"id":"s1","type":"screen","children":[
	  {"id":"l","type":"lottie","src":{"file":"ball.json"}},{"id":"x","type":"lottie","src":{"file":"lie.json"}}]}}`
	if ok, err := f.st.WorkspaceExposureSetTree(t.Context(), "acme", parkedID, &from, &to); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := f.st.WorkspaceExposureAssetsPut(t.Context(), "acme", parkedID, []store.WorkspaceExposureAsset{
		{Path: "ball.json", SHA256: "aa", MediaType: media.TypeLottie, Bytes: raw},
		{Path: "lie.json", SHA256: "bb", MediaType: media.TypeLottie, Bytes: []byte(`{}`)}}); err != nil {
		t.Fatal(err)
	}
	if w := f.as(bob, http.MethodGet, parkedBase+fluidFilesPath+"ball.json", nil); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), clean) {
		t.Errorf("the copy: %d, %d bytes", w.Code, w.Body.Len())
	}
	if w := f.as(bob, http.MethodGet, parkedBase+fluidFilesPath+"lie.json", nil); w.Code != http.StatusNotFound {
		t.Errorf("a copy that is none: %d, want 404", w.Code)
	}
	if len(f.fileReads) != 0 {
		t.Errorf("the workspace was read: %v", f.fileReads)
	}
}
