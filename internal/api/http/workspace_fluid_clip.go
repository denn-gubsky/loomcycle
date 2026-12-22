package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// A surface's video, audio and captions (RFC IR §4.5): pinned ones by hash
// and the workspace's own by path, both with byte ranges, which a player
// needs to seek and Safari to play at all. An answer is read a piece at a
// time, never held whole.

// fluidClipPiece is how much of a workspace's clip one read of its worker
// asks for, and so what one open answer holds.
const fluidClipPiece = 1 << 20

// clipReader reads a workspace's file in ranges: the lifecycle manager.
type clipReader interface {
	pictureReader
	StatRow(ctx context.Context, r store.WorkspaceRow, args workspace.FStatArgs) (workspace.FileInfo, error)
}

// clipLimit is the most bytes a clip of type mt may have, 0 when
// workspace.surface.media.video is off or mt is no clip's.
func (s *Server) clipLimit(mt string) int64 {
	c := s.cfg()
	if c == nil {
		return 0
	}
	return clipLimitOf(c.Workspace.Resolved().Surface.Media, mt)
}

func clipLimitOf(m config.WorkspaceSurfaceMedia, mt string) int64 {
	switch {
	case !m.Enabled || !m.Video:
		return 0
	case mt == media.TypeVTT:
		return media.MaxCaptions
	case mt == media.TypeMP4 || mt == media.TypeWebM:
		return int64(m.MaxVideoMB) << 20
	case slices.Contains([]string{media.TypeMP4Audio, media.TypeWebMAudio, media.TypeMP3, media.TypeOgg, media.TypeWAV}, mt):
		return int64(m.MaxAudioMB) << 20
	}
	return 0
}

// fluidClipFile is the workspace file an escaped ./_fluid/files/ path names
// and its type, "" when it is no clip's.
func fluidClipFile(escaped string) (rel, mt string) {
	rel, err := url.PathUnescape(escaped)
	if err != nil {
		return "", ""
	}
	return rel, fluid.ClipFileType(rel)
}

// playsClip reports whether e's tree, as this person sees it, plays the
// file or hash name, as list reads them.
func playsClip(e store.WorkspaceExposure, list func(fluid.Tree) []string, name string) bool {
	t, err := fluid.ParseTree([]byte(*e.FluidTree))
	return err == nil && slices.Contains(list(t), name)
}

// fluidClip serves a video, audio or caption file of the workspace. The
// owner too loads only one the tree names: a picture's older, wider rule is
// not repeated for files this large.
//
// The file is live, so it may change under an answer. One that shrinks ends
// the answer short of its Content-Length, which the browser sees as a failed
// load; its size and time are the ETag, so a player's next range of a file
// that changed starts over (If-Range).
func (s *Server) fluidClip(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, rel, mt string) {
	limit := s.clipLimit(mt)
	reader, ok := x.x.(clipReader)
	if !ok || limit == 0 || !playsClip(e, fluid.ClipFiles, rel) {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	fi, err := reader.StatRow(r.Context(), row, workspace.FStatArgs{Path: rel})
	if err != nil || fi.Type != workspace.EntryFile || fi.Size > limit {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	setClipHeaders(w.Header(), mt, "no-store", fmt.Sprintf("%x-%x", fi.Size, fi.MTime.UnixNano()))
	// #nosec G705 -- a file of the workspace the tree plays, served as its extension's type with nosniff under the picture policy
	http.ServeContent(w, r, "", fi.MTime, io.NewSectionReader(&liveClip{size: fi.Size, read: func(off, n int64) ([]byte, error) {
		var buf bytes.Buffer
		_, err := reader.GetFileRow(r.Context(), row, workspace.GetArgs{Path: rel, Offset: off, Length: n}, &buf, n)
		return buf.Bytes(), err
	}}, 0, fi.Size))
}

// setClipHeaders sets what every clip is served with: fluidMedia says why.
func setClipHeaders(h http.Header, mt, cache, etag string) {
	h.Set("Content-Type", mt)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", fluidPicturePolicy)
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("Cache-Control", cache)
	h.Set("ETag", `"`+etag+`"`)
}

// liveClip reads a file of size bytes in pieces of fluidClipPiece, keeping
// the last. For one goroutine.
type liveClip struct {
	size  int64
	read  func(off, n int64) ([]byte, error)
	at    int64
	piece []byte // the bytes at at, nil when none are kept
}

// ReadAt implements io.ReaderAt.
func (l *liveClip) ReadAt(b []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	n := 0
	for n < len(b) {
		if off >= l.size {
			return n, io.EOF
		}
		if l.piece == nil || off < l.at || off >= l.at+int64(len(l.piece)) {
			at := off - off%fluidClipPiece
			// Not min: this package declares its own, on ints.
			want := l.size - at
			if want > fluidClipPiece {
				want = fluidClipPiece
			}
			l.piece = nil
			p, err := l.read(at, want)
			if err != nil {
				return n, err
			}
			if int64(len(p)) != want {
				return n, io.ErrUnexpectedEOF
			}
			l.at, l.piece = at, p
		}
		c := copy(b[n:], l.piece[off-l.at:])
		n += c
		off += int64(c)
	}
	return n, nil
}

// fluidParkedClip is fluidClip for a parked surface: its copy, if the park
// had room for one.
func (s *Server) fluidParkedClip(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, rel, mt string) {
	p := x.persistenceOf()
	limit := s.clipLimit(mt)
	if p == nil || limit == 0 || !playsClip(e, fluid.ClipFiles, rel) {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	a, err := p.SurfaceAsset(r.Context(), e, rel)
	if err != nil || int64(len(a.Bytes)) > limit {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	setClipHeaders(w.Header(), mt, "no-store", a.SHA256)
	// #nosec G705 -- a copy of a file the tree plays, served as fluidClip served the file
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.Bytes))
}

// fluidPinnedClip serves pinned media sha, which the tree plays, read from
// the store part by part.
func (s *Server) fluidPinnedClip(w http.ResponseWriter, r *http.Request, row store.WorkspaceRow, sha string) {
	m, err := s.store.SurfaceMediaStat(r.Context(), row.TenantID, sha)
	if err != nil {
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			slog.WarnContext(r.Context(), "fluid media read failed", "tenant", row.TenantID, "err", err)
		}
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	// A type that is no clip's has no limit.
	if limit := s.clipLimit(m.MediaType); limit == 0 || m.Size > limit {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	setClipHeaders(w.Header(), m.MediaType, fluidMediaCacheControl, sha)
	// #nosec G705 -- media the core checked when it pinned them, served as their checked type with nosniff under the picture policy
	http.ServeContent(w, r, "", m.CreatedAt, store.OpenSurfaceMedia(r.Context(), s.store, m))
}
