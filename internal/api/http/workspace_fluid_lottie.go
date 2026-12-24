package http

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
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
// checked and built again, as a pinned one is when pinned.
func (s *Server) fluidLiveLottie(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, rel string) {
	var most int64
	if playsClip(e, fluid.LottieFiles, rel) {
		most = media.MaxLottieBytes
	}
	clean := s.fluidLotties.check(fluidWholeFile(x, r, e, row, rel, most))
	if clean == nil {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	sum := sha256.Sum256(clean)
	serveClip(x, w, r, row.ID, media.TypeLottie, "no-store", hex.EncodeToString(sum[:]), time.Time{}, bytes.NewReader(clean))
}

// lottieCache checks animations, one file at a time in each of its parts, and
// keeps the last answers: a check may take a fifth of a second, and a page
// may ask as often as the workspace's rate lets it.
type lottieCache [4]struct {
	mu   sync.Mutex
	kept []lottieChecked // the last used at the end
}

type lottieChecked struct {
	raw   [sha256.Size]byte
	clean []byte // nil for a file refused
}

// check answers b as media.CheckLottie builds it, or nil.
func (c *lottieCache) check(b []byte) []byte {
	if len(b) == 0 {
		return nil // no such file
	}
	sum := sha256.Sum256(b)
	part := &c[int(sum[0])%len(c)]
	part.mu.Lock()
	defer part.mu.Unlock()
	got := lottieChecked{raw: sum}
	if i := slices.IndexFunc(part.kept, func(k lottieChecked) bool { return k.raw == sum }); i >= 0 {
		got = part.kept[i]
		part.kept = slices.Delete(part.kept, i, i+1)
	} else {
		_, got.clean, _ = media.CheckLottie(b)
	}
	if len(part.kept) >= 4 {
		part.kept = slices.Delete(part.kept, 0, 1)
	}
	part.kept = append(part.kept, got)
	return got.clean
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
