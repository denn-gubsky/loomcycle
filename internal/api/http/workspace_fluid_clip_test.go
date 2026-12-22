package http

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// RFC IR §4.5: a surface's video, audio and captions, live from the
// workspace and pinned in the store, are served with ranges, a piece at a
// time, and only while the tree as the person sees it plays them.

// clipBytes is longer than two pieces, so a range can cross one.
var clipBytes = func() []byte {
	b := make([]byte, 2*fluidClipPiece+1000)
	for i := range b {
		b[i] = byte(i>>16) ^ byte(i*7)
	}
	return b
}()

var clipSHA = mediaSHA(clipBytes)

var clipFilesBase = surfaceBase + fluidFilesPath

func clipConfig(srv *Server, edit func(*config.WorkspaceSurfaceMedia)) {
	cfg := &config.Config{}
	m := &cfg.Workspace.Surface.Media
	m.Enabled, m.Video, m.MaxVideoMB, m.MaxAudioMB = true, true, 3, 1
	if edit != nil {
		edit(m)
	}
	srv.cfgHolder = config.NewHolder(cfg)
}

// stageClip keeps data for tenant in parts, as a pinned clip is.
func stageClip(t *testing.T, st store.Store, tenant, ct string, data []byte) {
	t.Helper()
	stage, err := store.NewSurfaceMediaStage(context.Background(), st, tenant, int64(len(data)), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if err := stage.Fill(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Commit(store.SurfaceMedia{MediaType: ct, DurationMS: 1000}); err != nil {
		t.Fatal(err)
	}
}

// clipSurface is alice's surface that plays a live and a pinned clip, with
// files in the workspace the tree does not name.
func clipSurface(t *testing.T, edit func(*config.WorkspaceSurfaceMedia)) *exposureFixture {
	t.Helper()
	tree := `{"rev":1,"root":{"id":"s1","type":"screen","children":[
	  {"id":"v","type":"video","sources":[{"src":{"file":"out/a b.mp4"}},{"src":{"media":"` + clipSHA + `"}}],
	   "captions":[{"src":{"file":"en.vtt"},"lang":"en"}],"poster":{"file":"p.png"}},
	  {"id":"a","type":"audio","src":{"file":"big.mp3"}},
	  {"id":"bobs","type":"video","visible_to":["user:bob"],"src":{"file":"bobs.mp4"}},
	  {"id":"img","type":"image","src":{"file":"other.png"}}]}}`
	f := surfaceExposureOf(t, false, tree, `{"from": "app", "wake": true}`)
	stageClip(t, f.st, "acme", "video/mp4", clipBytes)
	f.files = map[string][]byte{
		"out/a b.mp4": clipBytes, "en.vtt": []byte("WEBVTT\n"), "p.png": []byte("png"), "big.mp3": make([]byte, 1<<20+1),
		"bobs.mp4": []byte("bob"), "secret.mp4": []byte("secret"), "notes.vtt": []byte("WEBVTT\n"),
	}
	srv := &Server{store: f.st}
	clipConfig(srv, edit)
	f.fluid = srv.fluidSurface
	f.rebuild()
	return f
}

func TestFluidSurface_ServesClipsWithRanges(t *testing.T) {
	f := clipSurface(t, nil)
	for _, c := range []struct{ name, path, cache string }{
		{"live", clipFilesBase + "out/a%20b.mp4", "no-store"},
		{"pinned", mediaBase + clipSHA, fluidMediaCacheControl},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := f.as(alice, http.MethodGet, c.path, nil)
			if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), clipBytes) {
				t.Fatalf("whole file: %d (%d bytes)", w.Code, w.Body.Len())
			}
			for k, want := range map[string]string{
				"Content-Type": "video/mp4", "X-Content-Type-Options": "nosniff", "Content-Security-Policy": fluidPicturePolicy,
				"Cross-Origin-Resource-Policy": "cross-origin", "Cache-Control": c.cache, "Accept-Ranges": "bytes",
			} {
				if got := w.Header().Get(k); got != want {
					t.Errorf("%s = %q, want %q", k, got, want)
				}
			}
			etag := w.Header().Get("ETag")
			// Across the end of the first piece, and the file's tail.
			for _, r := range [][2]int{{fluidClipPiece - 5, fluidClipPiece + 5}, {len(clipBytes) - 7, len(clipBytes) - 1}, {0, 0}} {
				w := f.as(alice, http.MethodGet, c.path, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", r[0], r[1]), "If-Range": etag})
				if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), clipBytes[r[0]:r[1]+1]) {
					t.Errorf("range %v: %d (%d bytes)", r, w.Code, w.Body.Len())
				}
			}
			if w := f.as(alice, http.MethodGet, c.path, map[string]string{"Range": fmt.Sprintf("bytes=%d-", len(clipBytes))}); w.Code != http.StatusRequestedRangeNotSatisfiable {
				t.Errorf("a range past the end: %d", w.Code)
			}
			if w := f.as(alice, http.MethodHead, c.path, nil); w.Code != http.StatusOK || w.Body.Len() != 0 || w.Header().Get("Content-Length") != fmt.Sprint(len(clipBytes)) {
				t.Errorf("HEAD: %d, %d bytes, length %s", w.Code, w.Body.Len(), w.Header().Get("Content-Length"))
			}
		})
	}
	if w := f.as(alice, http.MethodGet, clipFilesBase+"en.vtt", nil); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/vtt" {
		t.Errorf("captions: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if w := f.as(alice, http.MethodGet, clipFilesBase+"p.png", nil); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("poster: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
}

// The owner too loads only a clip the tree plays for them, and every
// refusal is the same 404, given before the worker is asked anything.
func TestFluidSurface_ClipOnlyWhenTheTreePlaysIt(t *testing.T) {
	f := clipSurface(t, nil)
	for _, name := range []string{"secret.mp4", "notes.vtt", "bobs.mp4", "nope.mp4", "out%2f..%2fsecret.mp4", ".git/a.mp4"} {
		w := f.as(alice, http.MethodGet, clipFilesBase+name, nil)
		if w.Code == http.StatusOK || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
		}
	}
	if len(f.fileReads) != 0 {
		t.Errorf("the worker read %v", f.fileReads)
	}
	// Nor a pinned clip the tenant stores and the tree does not play.
	stageClip(t, f.st, "acme", "video/mp4", []byte("another"))
	for _, data := range []string{"another", "never stored"} {
		w := f.as(alice, http.MethodGet, mediaBase+mediaSHA([]byte(data)), nil)
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "no such media") {
			t.Errorf("pinned %q: %d %q, want the one 404", data, w.Code, w.Body.String())
		}
	}
}

func TestFluidSurface_ClipBoundsAndSwitch(t *testing.T) {
	live, pinned := clipFilesBase+"out/a%20b.mp4", mediaBase+clipSHA
	for _, c := range []struct {
		name string
		edit func(*config.WorkspaceSurfaceMedia)
		path string
		want int
	}{
		{"video off, live", func(m *config.WorkspaceSurfaceMedia) { m.Video = false }, live, 404},
		{"video off, pinned", func(m *config.WorkspaceSurfaceMedia) { m.Video = false }, pinned, 404},
		{"media off, live", func(m *config.WorkspaceSurfaceMedia) { m.Enabled = false }, live, 404},
		{"media off, pinned", func(m *config.WorkspaceSurfaceMedia) { m.Enabled = false }, pinned, 404},
		{"over max_video_mb, live", func(m *config.WorkspaceSurfaceMedia) { m.MaxVideoMB = 2 }, live, 404},
		{"over max_video_mb, pinned", func(m *config.WorkspaceSurfaceMedia) { m.MaxVideoMB = 2 }, pinned, 404},
		{"over max_audio_mb", nil, clipFilesBase + "big.mp3", 404},
		{"within max_audio_mb", func(m *config.WorkspaceSurfaceMedia) { m.MaxAudioMB = 2 }, clipFilesBase + "big.mp3", 200},
	} {
		if w := clipSurface(t, c.edit).as(alice, http.MethodGet, c.path, nil); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.want)
		}
	}
	f := clipSurface(t, nil)
	f.statFile = func(fi *workspace.FileInfo) { fi.Type = workspace.EntryLink }
	if w := f.as(alice, http.MethodGet, live, nil); w.Code != http.StatusNotFound {
		t.Errorf("a link: %d, want 404", w.Code)
	}
}

// A file that changed between two ranges starts the player over, and one
// that shrank under an answer ends it short rather than as if whole.
func TestFluidSurface_LiveClipThatChanged(t *testing.T) {
	f := clipSurface(t, nil)
	path := clipFilesBase + "out/a%20b.mp4"
	etag := f.as(alice, http.MethodHead, path, nil).Header().Get("ETag")
	f.files["out/a b.mp4"] = clipBytes[:1000]
	if w := f.as(alice, http.MethodGet, path, map[string]string{"Range": "bytes=10-19", "If-Range": etag}); w.Code != http.StatusOK || w.Body.Len() != 1000 {
		t.Errorf("a changed file's range: %d (%d bytes), want the whole new file", w.Code, w.Body.Len())
	}
	f.statFile = func(fi *workspace.FileInfo) { fi.Size = 5000 }
	w := f.as(alice, http.MethodGet, path, nil)
	if w.Header().Get("Content-Length") != "5000" || w.Body.Len() != 0 {
		t.Errorf("a file that shrank: length %s, %d bytes sent", w.Header().Get("Content-Length"), w.Body.Len())
	}
}

// A hash stored as something no player takes is not served as a clip.
func TestFluidSurface_PinnedClipMustBeAClip(t *testing.T) {
	data := []byte("<script>")
	f := surfaceExposureOf(t, false, `{"rev":1,"root":{"id":"v","type":"video","src":{"media":"`+mediaSHA(data)+`"}}}`, `{"from": "app"}`)
	stageClip(t, f.st, "acme", "text/html", data)
	srv := &Server{store: f.st}
	clipConfig(srv, nil)
	f.fluid = srv.fluidSurface
	f.rebuild()
	if w := f.as(alice, http.MethodGet, mediaBase+mediaSHA(data), nil); w.Code != http.StatusNotFound {
		t.Errorf("%d %q, want 404", w.Code, w.Header().Get("Content-Type"))
	}
}

// Each person of a shared surface loads the clips their own view plays.
func TestFluidSurface_ClipsFollowEachPersonsView(t *testing.T) {
	f := newSharedFixture(t, `{"rev":1,"root":{"id":"s1","type":"screen","children":[
	  {"id":"all","type":"text","text":"hi"},
	  {"id":"bobs","type":"video","visible_to":["user:bob"],"src":{"file":"bobs.mp4"}}]}}`, lifecycle.SharingLimits{})
	f.files = map[string][]byte{"bobs.mp4": []byte("bob")}
	clipConfig(f.srv, nil)
	for _, c := range []struct {
		who  *auth.Principal
		want int
	}{{bob, 200}, {carol, 404}, {alice, 404}} {
		if w := f.as(c.who, http.MethodGet, sharedBase+fluidFilesPath+"bobs.mp4", nil); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.who.Subject, w.Code, c.want)
		}
	}
}

// A parked surface plays the copy its park made, with ranges, and never asks
// the workspace.
func TestFluidSurface_ParkedClipIsTheCopy(t *testing.T) {
	f := newParkedFixture(t)
	ctx := context.Background()
	from, to := parkedTree, `{"rev":4,"root":{"id":"s1","type":"screen","children":[
	  {"id":"v","type":"video","src":{"file":"a.mp4"}},{"id":"w","type":"video","src":{"file":"gone.mp4"}}]}}`
	if ok, err := f.st.WorkspaceExposureSetTree(ctx, "acme", parkedID, &from, &to); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := f.st.WorkspaceExposureAssetsPut(ctx, "acme", parkedID, []store.WorkspaceExposureAsset{
		{Path: "a.mp4", SHA256: "aa", MediaType: "video/mp4", Bytes: []byte("0123456789")},
		{Path: "unnamed.mp4", SHA256: "bb", MediaType: "video/mp4", Bytes: []byte("x")}}); err != nil {
		t.Fatal(err)
	}
	clipConfig(f.srv, nil)
	f.files = map[string][]byte{"gone.mp4": []byte("live")}
	w := f.as(bob, http.MethodGet, parkedBase+fluidFilesPath+"a.mp4", map[string]string{"Range": "bytes=2-4"})
	if w.Code != http.StatusPartialContent || w.Body.String() != "234" || w.Header().Get("Content-Type") != "video/mp4" {
		t.Errorf("the copy: %d %q %q", w.Code, w.Body, w.Header().Get("Content-Type"))
	}
	for _, name := range []string{"unnamed.mp4", "gone.mp4"} {
		if w := f.as(alice, http.MethodGet, parkedBase+fluidFilesPath+name, nil); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", name, w.Code)
		}
	}
	if len(f.fileReads) != 0 {
		t.Errorf("the workspace was read: %v", f.fileReads)
	}
}

// Several ranges are answered whole, so a header of one-byte ranges in turn
// about cannot make the worker read a piece for each.
func TestFluidSurface_ClipAnswersSeveralRangesWhole(t *testing.T) {
	f := clipSurface(t, nil)
	w := f.as(alice, http.MethodGet, clipFilesBase+"out/a%20b.mp4", map[string]string{"Range": fmt.Sprintf("bytes=0-0,%d-%d,1-1", fluidClipPiece, fluidClipPiece)})
	if w.Code != http.StatusOK || w.Body.Len() != len(clipBytes) || len(f.fileReads) != 3 {
		t.Errorf("%d, %d bytes, %d reads; want the whole file in 3", w.Code, w.Body.Len(), len(f.fileReads))
	}
}

// Clips count against the workspace's bytes_per_second.
func TestFluidSurface_ClipsKeepTheByteRate(t *testing.T) {
	for _, path := range []string{clipFilesBase + "en.vtt", mediaBase + clipSHA} {
		f := clipSurface(t, nil)
		f.lim.BytesPerSecond = 1 << 30
		f.rebuild()
		var rated bool
		inner := f.fluid
		f.fluid = func(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, p auth.Principal, rest string, frame *frameAdmission) bool {
			done := inner(x, w, r, e, row, p, rest, frame)
			c := x.gate.by[row.ID]
			rated = c != nil && c.bytes.tokens < c.bytes.burst
			return done
		}
		f.rebuild()
		if w := f.as(alice, http.MethodGet, path, nil); w.Code != http.StatusOK || !rated {
			t.Errorf("%s: %d, counted against the byte rate: %v", path, w.Code, rated)
		}
	}
}
