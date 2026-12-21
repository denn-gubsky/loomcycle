package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IR §4.2 and Amendment 1: the core serves a pinned media file on the
// surface's own path, ./_fluid/media/<sha256>, only when the tree as the
// person sees it shows that hash, only from the surface's own tenant, with
// ranges, nosniff, the picture policy and CORP cross-origin.

var mediaBase = surfaceBase + fluidMediaPath

// mediaBytes is a stored picture large enough for a range to be partial.
var mediaBytes = append([]byte("\x89PNG\r\n\x1a\n"), []byte(strings.Repeat("p", 4096))...)

func mediaSHA(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

var (
	shownMedia   = mediaSHA(mediaBytes)
	hiddenMedia  = mediaSHA([]byte("hidden"))
	foreignMedia = mediaSHA([]byte("foreign"))
	unnamedMedia = mediaSHA([]byte("unnamed"))
)

// mediaSurface is alice's surface whose tree shows shownMedia, names
// hiddenMedia only on a node for bob alone, and names foreignMedia, which
// only another tenant stores. acme stores shown, hidden and unnamed media.
func mediaSurface(t *testing.T, enabled bool) *exposureFixture {
	t.Helper()
	tree := `{"rev":1,"root":{"id":"s1","type":"screen","children":[
	  {"id":"pic","type":"image","alt":"x","src":{"document":{"scope":"user","chunk_id":"c1"},"media":"` + shownMedia + `"}},
	  {"id":"bobs","type":"image","alt":"x","visible_to":["user:bob"],"src":{"media":"` + hiddenMedia + `"}},
	  {"id":"far","type":"image","alt":"x","src":{"media":"` + foreignMedia + `"}}]}}`
	f := surfaceExposureOf(t, false, tree, `{"from": "app", "wake": true}`)
	ctx := context.Background()
	put := func(tenant string, data []byte) {
		m := store.SurfaceMedia{TenantID: tenant, SHA256: mediaSHA(data), MediaType: "image/png", Size: int64(len(data)), Data: data}
		if _, err := f.st.SurfaceMediaPut(ctx, m, 1<<30); err != nil {
			t.Fatal(err)
		}
	}
	put("acme", mediaBytes)
	put("acme", []byte("hidden"))
	put("acme", []byte("unnamed"))
	put("other", []byte("foreign"))
	cfg := &config.Config{}
	cfg.Workspace.Surface.Media.Enabled = enabled
	srv := &Server{store: f.st, cfgHolder: config.NewHolder(cfg)}
	f.fluid = srv.fluidSurface
	f.rebuild()
	return f
}

func TestFluidSurface_ServesPinnedMediaWithRanges(t *testing.T) {
	f := mediaSurface(t, true)
	w := f.as(alice, http.MethodGet, mediaBase+shownMedia, nil)
	if w.Code != http.StatusOK || w.Body.String() != string(mediaBytes) {
		t.Fatalf("whole file: %d (%d bytes)", w.Code, w.Body.Len())
	}
	h := w.Header()
	for k, want := range map[string]string{
		"Content-Type":                 "image/png",
		"X-Content-Type-Options":       "nosniff",
		"Content-Security-Policy":      fluidPicturePolicy,
		"Cross-Origin-Resource-Policy": "cross-origin",
		"Cache-Control":                fluidMediaCacheControl,
		"ETag":                         `"` + shownMedia + `"`,
		"Accept-Ranges":                "bytes",
	} {
		if got := h.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if n := f.seenCount(); n != 0 {
		t.Errorf("the workspace was asked %d times for pinned media", n)
	}

	w = f.as(alice, http.MethodGet, mediaBase+shownMedia, map[string]string{"Range": "bytes=8-15"})
	if w.Code != http.StatusPartialContent || w.Body.String() != "pppppppp" {
		t.Fatalf("range: %d %q", w.Code, w.Body.String())
	}
	if got, want := w.Header().Get("Content-Range"), "bytes 8-15/4104"; got != want {
		t.Errorf("Content-Range = %q, want %q", got, want)
	}

	w = f.as(alice, http.MethodGet, mediaBase+shownMedia, map[string]string{"If-None-Match": `"` + shownMedia + `"`})
	if w.Code != http.StatusNotModified {
		t.Errorf("If-None-Match the hash: %d, want 304", w.Code)
	}
	w = f.as(alice, http.MethodHead, mediaBase+shownMedia, nil)
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("HEAD: %d with %d bytes", w.Code, w.Body.Len())
	}
}

// One answer for every hash the person may not load: one only a node
// hidden from them names (the owner included: the store is the tenant's),
// one their tenant stores that the tree does not name, another tenant's
// even when the tree names it, an unknown hash, and any name that is not a
// lower-case sha256. So the route is no oracle of what any tenant stores.
func TestFluidSurface_MediaRouteIsOneNotFoundForAllElse(t *testing.T) {
	f := mediaSurface(t, true)
	for _, name := range []string{
		hiddenMedia,
		unnamedMedia,
		foreignMedia,
		strings.Repeat("4", 64),
		strings.ToUpper(shownMedia),
		shownMedia + ".png",
		"x/" + shownMedia,
		"",
	} {
		w := f.as(alice, http.MethodGet, mediaBase+name, nil)
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "no such media") {
			t.Errorf("%q: %d %q, want the one 404", name, w.Code, w.Body.String())
		}
	}
}

// With workspace.surface.media off, nothing is served, a hash the tree
// shows included.
func TestFluidSurface_MediaOffServesNone(t *testing.T) {
	f := mediaSurface(t, false)
	if w := f.as(alice, http.MethodGet, mediaBase+shownMedia, nil); w.Code != http.StatusNotFound {
		t.Errorf("media off: %d, want 404", w.Code)
	}
}
