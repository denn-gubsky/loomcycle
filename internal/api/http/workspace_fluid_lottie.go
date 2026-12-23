package http

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A surface's lottie nodes (RFC IR §4.9). A library draws them in the page
// itself, so the page is only ever given what media.CheckLottie built.

// fluidLottiePlayer serves that library, or its licence.
func fluidLottiePlayer(w http.ResponseWriter, r *http.Request, name string) {
	b, ct, ok := shell.Lottie(name)
	if !ok {
		http.Error(w, "no such file", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", shell.Policy)
	h.Set("Cache-Control", shell.FontCacheControl)
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		// #nosec G705 -- the library or its licence embedded in the binary (the name only picks among them), with its fixed content type
		_, _ = w.Write(b)
	}
}

// fluidLiveLottie serves an animation of the workspace, or its copy while
// the surface is parked. The agent may have written anything there, so it is
// checked and built again on each read, as a pinned one is when pinned.
func (s *Server) fluidLiveLottie(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, rel string) {
	var most int64
	if playsClip(e, fluid.LottieFiles, rel) {
		most = media.MaxLottieBytes
	}
	_, clean, err := media.CheckLottie(fluidWholeFile(x, r, e, row, rel, most))
	if err != nil {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	sum := sha256.Sum256(clean)
	serveClip(x, w, r, row.ID, media.TypeLottie, "no-store", hex.EncodeToString(sum[:]), time.Time{}, bytes.NewReader(clean))
}

// fluidPinnedLottie serves pinned media sha, which a lottie node of the tree
// names.
func (s *Server) fluidPinnedLottie(x *exposureHandler, w http.ResponseWriter, r *http.Request, row store.WorkspaceRow, sha string) {
	m, err := s.store.SurfaceMediaGet(r.Context(), row.TenantID, sha)
	var nf *store.ErrNotFound
	if err != nil && !errors.As(err, &nf) {
		slog.WarnContext(r.Context(), "fluid media read failed", "tenant", row.TenantID, "err", err)
	}
	if err != nil || m.MediaType != media.TypeLottie {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	serveClip(x, w, r, row.ID, m.MediaType, fluidMediaCacheControl, sha, m.CreatedAt, bytes.NewReader(m.Data))
}
