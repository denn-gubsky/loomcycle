package http

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// A surface's sound nodes (RFC IR §11): short files the page fetches once
// and decodes, so each is small enough to be read whole here.

// asSound reports whether the page asks for a file to play as a sound. It
// says so, as a tree may hold one file both as a clip and as a sound, and
// only a sound is decoded whole.
func asSound(r *http.Request) bool { return r.URL.Query().Get("as") == "sound" }

// soundLimits are the most bytes and the longest a sound may be; 0 when
// surfaces play none.
func (s *Server) soundLimits() (int64, time.Duration) {
	c := s.cfg()
	if c == nil || !c.Workspace.Surface.Media.SoundsOn() {
		return 0, 0
	}
	m := c.Workspace.Resolved().Surface.Media
	return int64(m.MaxSoundKB) << 10, time.Duration(m.MaxSoundS) * time.Second
}

// fluidLiveSound serves a sound file of the workspace, or its copy while the
// surface is parked. The agent may have written anything there, so it is
// checked on each read, as a pinned one is when it is pinned: a small file
// may hold hours, which the page would decode whole.
func (s *Server) fluidLiveSound(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, rel string) {
	most, longest := s.soundLimits()
	if !playsClip(e, fluid.SoundFiles, rel) {
		most = 0
	}
	b := fluidWholeFile(x, r, e, row, rel, most)
	if len(b) == 0 {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	info, err := media.CheckEffectSound(b, longest)
	if err != nil {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	sum := sha256.Sum256(b)
	serveClip(x, w, r, row.ID, info.MediaType, "no-store", hex.EncodeToString(sum[:]), time.Time{}, bytes.NewReader(b))
}

// fluidWholeFile reads file rel of the workspace, or its copy while the
// surface is parked, whole and for the caller to change; nil when it cannot
// or the file is over most bytes.
func fluidWholeFile(x *exposureHandler, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, rel string, most int64) []byte {
	if most <= 0 {
		return nil
	}
	if e.Parked() {
		if p := x.persistenceOf(); p != nil {
			if a, err := p.SurfaceAsset(r.Context(), e, rel); err == nil && int64(len(a.Bytes)) <= most {
				return bytes.Clone(a.Bytes)
			}
		}
		return nil
	}
	reader, ok := x.x.(clipReader)
	if !ok {
		return nil
	}
	fi, err := reader.StatRow(r.Context(), row, workspace.FStatArgs{Path: rel})
	if err != nil || fi.Type != workspace.EntryFile || fi.Size > most {
		return nil
	}
	var buf bytes.Buffer
	if _, err := reader.GetFileRow(r.Context(), row, workspace.GetArgs{Path: rel}, &buf, most); err != nil {
		return nil
	}
	return buf.Bytes()
}

// fluidPinnedSound serves pinned media sha, which a sound node of the tree
// must name.
func (s *Server) fluidPinnedSound(x *exposureHandler, w http.ResponseWriter, r *http.Request, row store.WorkspaceRow, t fluid.Tree, sha string) {
	most, longest := s.soundLimits()
	if !slices.Contains(fluid.SoundMedia(t), sha) {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	m, err := s.store.SurfaceMediaStat(r.Context(), row.TenantID, sha)
	var nf *store.ErrNotFound
	if err != nil && !errors.As(err, &nf) {
		slog.WarnContext(r.Context(), "fluid media read failed", "tenant", row.TenantID, "err", err)
	}
	if err != nil || !fluid.IsSoundType(m.MediaType) || m.Size > most || m.DurationMS > longest.Milliseconds() {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	serveClip(x, w, r, row.ID, m.MediaType, fluidMediaCacheControl, sha, m.CreatedAt, store.OpenSurfaceMedia(r.Context(), s.store, m))
}
