package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// RFC IR §4.2 and Amendment 1: the core serves a pinned media file on the
// surface's own path, ./_fluid/media/<sha256>, only when the tree as the
// person sees it shows that hash, only from the surface's own tenant, with
// ranges, nosniff, the picture policy and CORP cross-origin.

var mediaBase = surfaceBase + fluidMediaPath

// mediaBytes is a stored picture large enough for a range to be partial.
var mediaBytes = append([]byte("\x89PNG\r\n\x1a\n"), []byte(strings.Repeat("p", 4096))...)

// shownDrawing is a stored SVG.
var shownDrawing = []byte(`<svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0h9"></path></svg>`)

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
	  {"id":"drawn","type":"image","alt":"x","src":{"media":"` + mediaSHA(shownDrawing) + `"}},
	  {"id":"far","type":"image","alt":"x","src":{"media":"` + foreignMedia + `"}}]}}`
	f := surfaceExposureOf(t, false, tree, `{"from": "app", "wake": true}`)
	ctx := context.Background()
	put := func(tenant, mt string, data []byte) {
		m := store.SurfaceMedia{TenantID: tenant, SHA256: mediaSHA(data), MediaType: mt, Size: int64(len(data)), Data: data}
		if _, err := f.st.SurfaceMediaPut(ctx, m, 1<<30); err != nil {
			t.Fatal(err)
		}
	}
	put("acme", "image/png", mediaBytes)
	put("acme", "image/svg+xml", shownDrawing)
	put("acme", "image/png", []byte("hidden"))
	put("acme", "image/png", []byte("unnamed"))
	put("other", "image/png", []byte("foreign"))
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

// A pinned drawing opened as a page of its own runs nothing.
func TestFluidSurface_ServesAPinnedDrawingSandboxed(t *testing.T) {
	f := mediaSurface(t, true)
	w := f.as(alice, http.MethodGet, mediaBase+mediaSHA(shownDrawing), nil)
	h := w.Header()
	if w.Code != http.StatusOK || w.Body.String() != string(shownDrawing) || h.Get("Content-Type") != "image/svg+xml" ||
		h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != fluidPicturePolicy {
		t.Errorf("%d %s %v", w.Code, w.Body, h)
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

// putMedia stores data for tenant as a picture of type ct.
func putMedia(t *testing.T, st store.Store, tenant, ct string, data []byte) string {
	t.Helper()
	m := store.SurfaceMedia{TenantID: tenant, SHA256: mediaSHA(data), MediaType: ct, Size: int64(len(data)), Data: data}
	if _, err := st.SurfaceMediaPut(context.Background(), m, 1<<30); err != nil {
		t.Fatal(err)
	}
	return m.SHA256
}

func mediaOn(srv *Server) {
	cfg := &config.Config{}
	cfg.Workspace.Surface.Media.Enabled = true
	cfg.Workspace.Surface.Media.MaxPictureMB = 1
	srv.cfgHolder = config.NewHolder(cfg)
}

// On a shared surface each person loads the media their own view shows:
// bob a picture on a node for him alone, which carol and the owner do not
// see and so may not load.
func TestFluidSurface_MediaFollowsEachPersonsView(t *testing.T) {
	tree := `{"rev":1,"root":{"id":"s1","type":"screen","children":[
	  {"id":"all","type":"text","text":"hi"},
	  {"id":"bobs","type":"image","alt":"x","visible_to":["user:bob"],"src":{"media":"` + hiddenMedia + `"}}]}}`
	f := newSharedFixture(t, tree, lifecycle.SharingLimits{})
	putMedia(t, f.st, "acme", "image/png", []byte("hidden"))
	f.srv.store = f.st
	mediaOn(f.srv)
	for _, c := range []struct {
		who  *auth.Principal
		want int
	}{{bob, http.StatusOK}, {carol, http.StatusNotFound}, {alice, http.StatusNotFound}} {
		if w := f.as(c.who, http.MethodGet, sharedBase+fluidMediaPath+hiddenMedia, nil); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.who.Subject, w.Code, c.want)
		}
	}
}

// A hash the drawn tree does not show as a picture is not served: one only
// a prepared reaction would show, one on a non-image node, and stored media
// that is no picture or is over max_picture_mb.
func TestFluidSurface_MediaOnlyForPicturesTheTreeShows(t *testing.T) {
	inThen := mediaSHA([]byte("then"))
	onText := mediaSHA([]byte("text"))
	video := mediaSHA([]byte("video"))
	big := bytes.Repeat([]byte("b"), 1<<20+1)
	bigSHA := mediaSHA(big)
	tree := `{"rev":1,"root":{"id":"s1","type":"screen","children":[
	  {"id":"go","type":"button","label":"Go","on":{"press":{"event":"go","then":[
	    {"op":"replace","id":"go","node":{"id":"go","type":"image","src":{"media":"` + inThen + `"}}}]}}},
	  {"id":"t","type":"text","text":"x","src":{"media":"` + onText + `"}},
	  {"id":"v","type":"image","src":{"media":"` + video + `"}},
	  {"id":"b","type":"image","src":{"media":"` + bigSHA + `"}}]}}`
	f := surfaceExposureOf(t, false, tree, `{"from": "app", "wake": true}`)
	putMedia(t, f.st, "acme", "image/png", []byte("then"))
	putMedia(t, f.st, "acme", "image/png", []byte("text"))
	putMedia(t, f.st, "acme", "video/mp4", []byte("video"))
	putMedia(t, f.st, "acme", "image/png", big)
	srv := &Server{store: f.st}
	mediaOn(srv)
	f.fluid = srv.fluidSurface
	f.rebuild()
	for name, sha := range map[string]string{"then": inThen, "text node": onText, "video": video, "over the bound": bigSHA} {
		if w := f.as(alice, http.MethodGet, mediaBase+sha, nil); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", name, w.Code)
		}
	}
}

// The page learns a picture's hash and a text's words, never where the agent
// read them.
func TestFluidSnapshot_NamesNoSource(t *testing.T) {
	const doc = `"src":{"document":{"scope":"user","chunk_id":"SECRET"}`
	snap, err := snapshotOf(`{"rev":1,"root":{"id":"r","type":"stack","children":[
	  {"id":"p","type":"image",`+doc+`,"media":"`+shownMedia+`"}},{"id":"t","type":"text","text":"words",`+doc+`,"revision":2}}]}}`, false, false, "owner")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); strings.Contains(got, "SECRET") || !strings.Contains(got, shownMedia) || !strings.Contains(got, "words") {
		t.Errorf("the page is sent %s", got)
	}
}
