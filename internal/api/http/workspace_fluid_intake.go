package http

// workspace_fluid_intake.go — the core serves a FluidUI surface whole (RFC
// HM Amendments 1 and 2, ruled 2026-12-04).
//
// A surface is an exposure whose row holds a tree. Every path of it is the
// core's: the page (index.html, shell.js, shell.css) from the binary, the
// tree and its stream from the store, the workspace's pictures read through
// its worker and served so they run no script, and the person's posts. So
// every document and script in a surface's frame is the core's, and a post
// to ./_fluid/event is the core's own page acting on the person's gesture:
// the core checks it against the tree and publishes it as the person's
// (wsspec.PersonPublisher), within the link's bounds. No program in the
// workspace can publish on the surface's channels (the link refuses it) or
// serve anything in its frame.
//
// The exposure route has authenticated the page's own user before any of
// this: the frame capability (re-checked against the credential that minted
// it) or that user's bearer. A frame's page runs in an opaque origin, so no
// origin check is made; the capability in the address is the credential.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/fluideffects"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/streamwrite"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// A surface's own paths, beside its page's files.
const (
	fluidEventPath  = "/_fluid/event"
	fluidStatePath  = "/_fluid/state"
	fluidErrorPath  = "/_fluid/error"
	fluidTreePath   = "/_fluid/tree"
	fluidStreamPath = "/_fluid/stream"
	fluidFilesPath  = "/_fluid/files/"
	fluidFontsPath  = "/_fluid/fonts/"
	// fluidTenantFontsPath is a tenant's own font faces (RFC HM Amendment
	// 5 §A5.2), by hash; under fluidFontsPath, so matched first.
	fluidTenantFontsPath = "/_fluid/fonts/t/"
	// fluidMediaPath is the tenant's pinned media (RFC IR §4.2), by hash.
	fluidMediaPath = "/_fluid/media/"
	// fluidLottiePath is the library that draws lottie nodes (§4.9).
	fluidLottiePath = "/_fluid/lottie/"
)

// The bounds of a surface's stream and pictures.
const (
	// fluidStreamPoll is how often an open stream reads the stored tree.
	fluidStreamPoll = 500 * time.Millisecond
	// memberStreamRecheck bounds how often a shared surface's member's open
	// stream asks again whether they are still a member (RFC IH): an
	// unshare ends it within this, whatever the owner's streams' recheck.
	memberStreamRecheck = 5 * time.Second
	// fluidStreamKeepAlive is how long a quiet stream waits before a
	// comment keeps it open.
	fluidStreamKeepAlive = 15 * time.Second
	// fluidStreamLife bounds a stream when the operator sets no socket
	// lifetime; the page's EventSource opens another.
	fluidStreamLife = 4 * time.Hour
)

// fluidPicturePolicy keeps a picture from acting as a document: an SVG
// opened on its own runs no script and loads nothing.
const fluidPicturePolicy = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:"

// pictureReader reads a workspace's file for a surface's picture: the
// lifecycle manager's GetFileRow.
type pictureReader interface {
	GetFileRow(ctx context.Context, r store.WorkspaceRow, args workspace.GetArgs, out io.Writer, maxBytes int64) (int64, error)
}

// fluidTreeWriter stores a surface's tree by compare-and-set: the prepared
// reactions' writer (RFC HM Amendment 3).
type fluidTreeWriter interface {
	WorkspaceExposureSetTree(ctx context.Context, tenantID, id string, from, to *string) (bool, error)
}

// SetFluidIntake lets a surface's page publish the person's events through
// h, the link's handler (RFC HM Amendment 1), and apply their prepared
// reactions to the tree through trees, within lim (workspace.surface's
// bounds; Amendment 3). Boot wiring only, with the link; without it the
// posts are answered 503.
func (s *Server) SetFluidIntake(h *workspacelink.Handler, trees fluidTreeWriter, lim fluid.Limits) {
	s.fluidLink = h
	s.fluidTrees = trees
	s.fluidLimits = lim
}

// SetFluidEffects sets the hub that carries one-off effects to the surfaces'
// open pages (RFC IR §11). Boot wiring only; without it none is sent.
func (s *Server) SetFluidEffects(h *fluideffects.Hub) { s.fluidEffects = h }

// fluidSurface serves every path of a surface's exposure, and reports
// whether the exposure is a surface: anything else goes on to the
// workspace, as any page's requests do.
func (s *Server) fluidSurface(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, p auth.Principal, rest string, frame *frameAdmission) bool {
	if e.FluidTree == nil {
		return false
	}
	if rest == fluidEventPath || rest == fluidStatePath || rest == fluidComponentEventPath || rest == fluidErrorPath {
		s.fluidPost(x, w, r, e, row, p, rest)
		return true
	}
	// Every read below is answered from the tree as this person sees it
	// (RFC IH §6.4): a node hidden from them, its pictures and its
	// component's script are no more theirs than a node the tree lacks.
	// The stream filters each revision itself.
	stored := e
	e, ok := fluidPersonalExposure(r.Context(), x, e, p)
	if !ok {
		fluidAnswer(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable"})
		return true
	}
	clip, clipType := fluidClipFile(strings.TrimPrefix(rest, fluidFilesPath))
	switch {
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		w.Header().Set("Allow", "GET, HEAD")
		fluidAnswer(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
	case rest == fluidTreePath:
		fluidTreeAnswer(w, *e.FluidTree, false, e.Parked(), e.MemberRole)
	case rest == fluidStreamPath:
		fluidStream(x, w, r, stored, p, frame, func(ctx context.Context, d *string) *string {
			return s.fluidMemberDesign(ctx, row, stored, p.Subject, d)
		}, s.fluidPresence(x, row, p), s.fluidEffects)
	case strings.HasPrefix(rest, fluidLottiePath):
		fluidLottiePlayer(w, r, strings.TrimPrefix(rest, fluidLottiePath))
	case strings.HasPrefix(rest, fluidFilesPath) && fluid.LottieFile(clip):
		s.fluidLiveLottie(x, w, r, e, row, clip)
	case strings.HasPrefix(rest, fluidFilesPath) && clipType != "" && asSound(r):
		s.fluidLiveSound(x, w, r, e, row, clip)
	case strings.HasPrefix(rest, fluidFilesPath) && clipType != "" && e.Parked():
		s.fluidParkedClip(x, w, r, e, clip, clipType)
	case strings.HasPrefix(rest, fluidFilesPath) && clipType != "":
		s.fluidClip(x, w, r, e, row, clip, clipType)
	case strings.HasPrefix(rest, fluidFilesPath) && e.Parked():
		// A parked surface's files are the copies its park made (RFC IH
		// D24): its workspace is never read.
		fluidParkedPicture(x, w, r, e, strings.TrimPrefix(rest, fluidFilesPath))
	case strings.HasPrefix(rest, fluidFilesPath):
		fluidPicture(x, w, r, e, row, strings.TrimPrefix(rest, fluidFilesPath))
	case strings.HasPrefix(rest, fluidComponentPath) && e.Parked():
		fluidParkedComponent(x, w, r, e, strings.TrimPrefix(rest, fluidComponentPath))
	case strings.HasPrefix(rest, fluidComponentPath):
		fluidComponentScript(x, w, r, e, row, strings.TrimPrefix(rest, fluidComponentPath))
	case rest == fluidMapPath:
		s.fluidMapInfo(w)
	case strings.HasPrefix(rest, fluidTilesPath):
		s.fluidTile(x, w, r, e, row, strings.TrimPrefix(rest, fluidTilesPath))
	case strings.HasPrefix(rest, fluidMediaPath):
		s.fluidMedia(x, w, r, e, row, strings.TrimPrefix(rest, fluidMediaPath))
	case strings.HasPrefix(rest, fluidTenantFontsPath):
		s.fluidTenantFont(w, r, e, row, strings.TrimPrefix(rest, fluidTenantFontsPath))
	case strings.HasPrefix(rest, fluidFontsPath):
		fluidFont(w, r, strings.TrimPrefix(rest, fluidFontsPath))
	default:
		b, ct, ok := shell.Asset(rest)
		if !ok {
			http.Error(w, "no such page", http.StatusNotFound)
			return true
		}
		h := w.Header()
		h.Set("Content-Type", ct)
		h.Set("Content-Security-Policy", shell.PolicyFor(s.fluidPageOrigins(r)...))
		h.Set("X-DNS-Prefetch-Control", "off")
		h.Set("Permissions-Policy", shell.PagePermissionsPolicy)
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Length", strconv.Itoa(len(b)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			// #nosec G705 -- the shell's own asset embedded in the binary (the path only picks among them), with its fixed content type and the shell's policy
			_, _ = w.Write(b)
		}
	}
	return true
}

// fluidPageOrigins are the origins a surface's page may be shown at, for
// shell.PolicyFor: the request's host under https and under http (the
// scheme a TLS-terminating proxy hides from us; naming the same host under
// both reaches nothing new), and LOOMCYCLE_PUBLIC_URL's origin for a proxy
// that rewrites Host. PolicyFor drops any that is not a plain origin.
func (s *Server) fluidPageOrigins(r *http.Request) []string {
	out := []string{"https://" + r.Host, "http://" + r.Host}
	if c := s.cfg(); c != nil {
		if pub, err := url.Parse(strings.TrimSpace(c.Env.PublicURL)); err == nil && pub.Host != "" {
			out = append(out, pub.Scheme+"://"+pub.Host)
		}
	}
	return out
}

// fluidFont serves a bundled font file or its licence (RFC HM Amendment 4,
// §A4.4): the binary's own bytes, the same for every surface, cached long
// because each font file's name carries its hash.
func fluidFont(w http.ResponseWriter, r *http.Request, name string) {
	b, ct, ok := shell.Font(name)
	if !ok {
		http.Error(w, "no such font", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Content-Security-Policy", shell.Policy)
	h.Set("Cache-Control", shell.FontCacheControl)
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		// #nosec G705 -- a font or licence embedded in the binary (the name only picks among them), with its fixed content type
		_, _ = w.Write(b)
	}
}

// fluidTenantFont serves one of the surface tenant's font faces (RFC HM
// Amendment 5 §A5.2): name is <sha256>.woff2, and the face is served only
// when the surface's pinned design names that hash, read from the store in
// the tenant of the surface's own workspace. Every other request is the
// same 404 whether or not any tenant stores the hash, so the route is no
// oracle of what is stored; the exposure route has already authenticated
// the page's user, as for the bundled fonts.
func (s *Server) fluidTenantFont(w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, name string) {
	sha, ok := strings.CutSuffix(name, ".woff2")
	if !ok || !fluid.IsFontSHA256(sha) || s.store == nil || e.FluidDesign == nil {
		http.Error(w, "no such font", http.StatusNotFound)
		return
	}
	d, err := fluid.ParseDesignState([]byte(*e.FluidDesign))
	if err != nil || !d.Resolved.NamesFontFile(sha) {
		http.Error(w, "no such font", http.StatusNotFound)
		return
	}
	f, err := s.store.FontFileGet(r.Context(), row.TenantID, sha)
	if err != nil {
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			slog.WarnContext(r.Context(), "fluid tenant font read failed", "tenant", row.TenantID, "err", err)
		}
		http.Error(w, "no such font", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "font/woff2")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", shell.Policy)
	h.Set("Cache-Control", shell.FontCacheControl)
	h.Set("Content-Length", strconv.Itoa(len(f.Data)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		// #nosec G705 -- a font face the tenant operator stored (checked as WOFF2 at upload), served as font/woff2 with nosniff under the page's policy
		_, _ = w.Write(f.Data)
	}
}

// fluidMediaCacheControl caches a pinned media file for a year: its address
// is its hash, so its bytes never change. private: the file is the
// tenant's, never a shared cache's.
const fluidMediaCacheControl = "private, max-age=31536000, immutable"

// fluidMedia serves one of the tenant's pinned media files (RFC IR §4.2):
// sha is the file's sha256, served only when the tree as this person sees
// it (e is already filtered, RFC IH §6.4) shows it. The owner is held to
// the same rule, since the store is the tenant's, not the surface's. Every
// refusal is the same 404 whether or not the tenant stores the hash, so
// the route is no oracle of what is stored. The file is read from the
// store in the tenant of the surface's own workspace.
//
// It is served with byte ranges (206), nosniff and the picture policy, so
// no file acts as a document, and with Cross-Origin-Resource-Policy
// cross-origin: the page's opaque origin makes its own load cross-origin,
// and same-origin would block it in every engine (RFC IR Amendment 1).
// What decides access is the frame capability in the address, as for
// pictures.
func (s *Server) fluidMedia(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, sha string) {
	c := s.cfg()
	if c == nil || !c.Workspace.Surface.Media.Enabled || s.store == nil || !fluid.IsMediaSHA256(sha) {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	t, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err == nil && asSound(r) {
		s.fluidPinnedSound(x, w, r, row, t, sha)
		return
	}
	if err == nil && slices.Contains(fluid.LottieMedia(t), sha) {
		s.fluidPinnedLottie(x, w, r, row, sha)
		return
	}
	if err == nil && slices.Contains(fluid.ClipMedia(t), sha) && !slices.Contains(fluid.PictureMedia(t), sha) {
		s.fluidPinnedClip(x, w, r, row, sha)
		return
	}
	if err != nil || !slices.Contains(fluid.PictureMedia(t), sha) {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	m, err := s.store.SurfaceMediaGet(r.Context(), row.TenantID, sha)
	if err != nil {
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			slog.WarnContext(r.Context(), "fluid media read failed", "tenant", row.TenantID, "err", err)
		}
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	// A picture's row is read whole, so max_picture_mb is what one request
	// may hold in memory.
	maxBytes := int64(c.Workspace.Resolved().Surface.Media.MaxPictureMB) << 20
	if !strings.HasPrefix(m.MediaType, "image/") || m.Size > maxBytes || int64(len(m.Data)) > maxBytes {
		http.Error(w, "no such media", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", m.MediaType)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", fluidPicturePolicy)
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("Cache-Control", fluidMediaCacheControl)
	h.Set("ETag", `"`+sha+`"`)
	// #nosec G705 -- media the core checked by signature when it pinned them, served as their checked type with nosniff under the picture policy
	http.ServeContent(w, r, "", m.CreatedAt, bytes.NewReader(m.Data))
}

// fluidSnapshot is what the page reads: the tree and its revision, and
// whether the surface has closed.
type fluidSnapshot struct {
	Fluid  int         `json:"fluid"`
	Rev    int         `json:"rev"`
	Tree   *fluid.Node `json:"tree"`
	Closed bool        `json:"closed"`
	// Away says the surface is parked (RFC IH §6.13.3): no agent is
	// serving it, and what the person does is kept for a later run. The
	// page's shell, not the tree, draws it, so no content can hide it.
	Away bool `json:"away,omitempty"`
	// Role is a member's role on a shared surface, participant or viewer
	// (RFC IH §8, P5): a viewer's page draws its controls disabled and
	// posts no gesture. The intake refuses a viewer's gesture whatever the
	// page does; this only spares the person a tap that cannot work. Absent
	// for the owner, so an owner's snapshot is as before.
	Role string `json:"role,omitempty"`
	// Transition is the hint of the command that made Rev, for the page
	// to animate it by; absent, the page morphs.
	Transition json.RawMessage `json:"transition,omitempty"`
}

func snapshotOf(stored string, closed, away bool, role string) (fluidSnapshot, error) {
	t, err := fluid.ParseTree([]byte(stored))
	if err != nil {
		return fluidSnapshot{}, err
	}
	if err := fluid.HideSources(t); err != nil {
		return fluidSnapshot{}, err
	}
	// Normalised again on the way out: a tree stored before the core
	// normalised hints may hold one the page does not read.
	return fluidSnapshot{Fluid: fluid.Version, Rev: t.Rev, Tree: t.Root, Closed: closed, Away: away && !closed, Role: role, Transition: fluid.NormalizeTransition(t.Transition)}, nil
}

func fluidTreeAnswer(w http.ResponseWriter, stored string, closed, away bool, role string) {
	snap, err := snapshotOf(stored, closed, away, role)
	if err != nil {
		fluidAnswer(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	fluidAnswer(w, http.StatusOK, snap)
}

// fluidDataFrame is the data model the page reads (RFC HR §4): the stored
// {rev, values}, or the empty model at revision 0 when none is stored. It
// is read through fluid.ParseData, so what goes out is always that shape,
// its numbers kept exact. false when the stored text is unreadable.
func fluidDataFrame(stored *string) ([]byte, bool) {
	var raw []byte
	if stored != nil {
		raw = []byte(*stored)
	}
	d, err := fluid.ParseData(raw)
	if err != nil {
		return nil, false
	}
	b, err := json.Marshal(d)
	return b, err == nil
}

// fluidDesignFrame is the design the page draws (fluid.DesignFrame). ok is
// false when no design is stored or the stored text is unreadable: either
// way the page keeps the look it has.
func fluidDesignFrame(stored *string) ([]byte, bool) {
	if stored == nil {
		return nil, false
	}
	d, err := fluid.ParseDesignState([]byte(*stored))
	if err != nil {
		return nil, false
	}
	b, err := fluid.DesignFrame(d)
	return b, err == nil
}

// storedText is s's text, "" for nil: how the stream compares a stored
// column from one read to the next.
func storedText(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// fluidStream streams the surface's tree as server-sent events: at once,
// on every change, and when the surface closes, which ends the stream. A
// page that reconnects reads the whole tree again, so it misses nothing.
//
// Beside the tree it streams the surface's data model (RFC HR §4): an
// "event: data" frame with the whole model, sent at once right after the
// first snapshot (in the same flush, so the page never draws a tree
// without its data) and again whenever the stored model changes. A data
// change sends no snapshot and a tree change no data frame: the two have
// revisions of their own, and the page applies a data frame to the bound
// nodes only. The design (RFC HM Amendment 4) travels the same way, as an
// "event: design" frame after the data when one is stored, and again on
// every change of it.
//
// It is held to what an open socket of the page is (serveSocket): it ends
// at the credential's own end, and every recheck it resolves the credential
// again (a token revoked, retired or expired, or a user disabled, ends it),
// opens the page again (closed, it ends) and, through a frame, checks the
// frame's life. Without those checks it is not opened.
//
// An "event: effect" frame is a list of effects the page plays once (RFC IR
// §11). It carries what has changed since the last poll first, so an effect
// on a node the agent has just drawn finds it.
//
// Each revision is filtered for the person (RFC IH §6.4) before it is sent,
// and a member's design carries their own theme (memberDesign, D6). Their
// groups are read again on every recheck, so a node shown to a group they
// joined or left is sent or taken back then.
func fluidStream(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, p auth.Principal, frame *frameAdmission,
	memberDesign func(context.Context, *string) *string, presence func(context.Context, store.WorkspaceExposure, presenceMark), hub *fluideffects.Hub) {
	if x.reauth == nil || x.expiry == nil {
		http.Error(w, "the page's stream cannot be checked on this server", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	// Under a deadline a frame: the rechecks below cannot end a stream that is
	// blocked writing to a page that stopped reading.
	out := streamwrite.New(w)
	defer out.Finish()
	// writeEvent writes one event without flushing it, so a snapshot and its
	// data can go out together.
	writeEvent := func(event string, b []byte) bool {
		_, err := fmt.Fprintf(out, "event: %s\ndata: %s\n\n", event, b)
		return err == nil
	}
	away := e.Parked()
	// who is the person as the latest admission saw them: a member's role
	// is taken again at every recheck, so a demotion narrows what the
	// stream sends at once.
	who := e
	viewer := func(ctx context.Context, stored string) fluid.Viewer {
		t, _ := fluid.ParseTree([]byte(stored))
		return fluidViewerOf(ctx, x, who, p, t)
	}
	view := viewer(r.Context(), *e.FluidTree)
	// viewGroups is whether view was built from a tree naming a group, so
	// with the person's groups read: one built without them is built again
	// as soon as the tree names one, not only at the next recheck.
	viewGroups := fluidNamesGroups(*e.FluidTree)
	// sentKey is the view of the last snapshot sent; lastKey that of the
	// last stored tree read, sent or not.
	var sentKey, lastKey fluidViewKey
	// sentRole is the member's role the last snapshot carried: a role
	// changed at a recheck is sent at once, so a viewer made a participant
	// (or the other way) has their controls drawn as they now are.
	var sentRole string
	snapshot := func(stored string, closed bool) bool {
		personal, key, ok := fluidPersonalView(stored, view)
		if !ok {
			return false
		}
		sentKey, lastKey, sentRole = key, key, who.MemberRole
		snap, err := snapshotOf(personal, closed, away, who.MemberRole)
		if err != nil {
			return false
		}
		b, _ := json.Marshal(snap)
		return writeEvent("snapshot", b)
	}
	// data writes the data model's frame. An unreadable stored model is
	// skipped, not the stream's end: the page keeps the values it has.
	data := func(stored *string) bool {
		b, ok := fluidDataFrame(stored)
		if !ok {
			slog.WarnContext(r.Context(), "fluid surface: the stored data model is unreadable; not sent", "exposure_id", e.ID)
			return true
		}
		return writeEvent("data", b)
	}
	// design writes the design's frame, when one is stored and readable.
	design := func(stored *string) bool {
		b, ok := fluidDesignFrame(memberDesign(r.Context(), stored))
		if !ok {
			if stored != nil {
				slog.WarnContext(r.Context(), "fluid surface: the stored design is unreadable; not sent", "exposure_id", e.ID)
			}
			return true
		}
		return writeEvent("design", b)
	}
	send := func(stored string, closed bool) bool {
		return snapshot(stored, closed) && out.Flush() == nil
	}
	life := fluidStreamLife
	if x.lim.SocketLifetime > 0 {
		life = x.lim.SocketLifetime
	}
	ctx, cancel := context.WithTimeout(r.Context(), life)
	defer cancel()
	last, lastData, lastDesign := *e.FluidTree, storedText(e.FluidData), storedText(e.FluidDesign)
	if !snapshot(last, false) || !data(e.FluidData) || !design(e.FluidDesign) || out.Flush() != nil {
		return
	}
	// Presence (RFC IH §6.8): the person is on the page from its first frame
	// until the stream ends, recorded at most every PresenceEvery.
	presence(ctx, who, presenceHere)
	seenAt := time.Now()
	// A stream ended because the person was refused at a recheck leaves
	// no last_seen (presenceRefused): an erasure may have just removed it.
	gone := presenceGone
	defer func() { presence(r.Context(), who, gone) }()
	var credentialEnd <-chan time.Time
	if until := x.expiry(r); !until.IsZero() {
		t := time.NewTimer(time.Until(until))
		defer t.Stop()
		credentialEnd = t.C
	}
	every := x.recheckEvery()
	if e.IsMember() && every > memberStreamRecheck {
		// The poll no longer reads the member list, so this is how soon an
		// unshare reaches an open member stream: a bound of its own.
		every = memberStreamRecheck
	}
	// now is who the person is, for the hub, which asks from its senders'
	// goroutines.
	var now atomic.Pointer[store.WorkspaceExposure]
	admitted := who
	now.Store(&admitted)
	page, leave := hub.Open(e.ID, func(ctx context.Context, t fluid.Tree, play fluideffects.Play) bool {
		return len(fluidPlayFor(ctx, x, *now.Load(), p, t, play)) > 0
	})
	defer leave()
	var plays []fluideffects.Play
	recheck := time.NewTicker(every)
	defer recheck.Stop()
	poll, quiet := time.NewTicker(fluidStreamPoll), time.Now()
	defer poll.Stop()
	for {
		if len(plays) > 0 {
			t, _ := fluid.ParseTree([]byte(last))
			for _, play := range plays {
				list := fluidPlayFor(ctx, x, who, p, t, play)
				if len(list) == 0 {
					continue
				}
				frame := map[string]any{"effects": list}
				if play.Chained {
					frame["chained"] = true
				}
				if b, _ := json.Marshal(frame); !writeEvent("effect", b) || out.Flush() != nil {
					return
				}
				quiet = time.Now()
			}
			plays = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-credentialEnd:
			return
		case <-recheck.C:
			cur, err := x.reauth(r)
			if err != nil || cur.TenantID != p.TenantID || cur.Subject != p.Subject {
				gone = presenceRefused
				return
			}
			// Opened again under the credential just resolved, not the one
			// the stream opened with: a member's admission asks the
			// request's own credential's rules (CallerCeiling), so a deny
			// added since ends the stream (as reopenDocumentFeed does).
			open, _, err := x.x.OpenExposureAs(auth.WithPrincipal(ctx, cur), p.TenantID, p.Subject, e.ID)
			if err != nil {
				gone = presenceRefused
				send(last, true)
				return
			}
			if frame != nil && !frame.validFor(open, time.Now()) {
				gone = presenceRefused
				return
			}
			// The person's role and groups as of now: a tree they now see
			// otherwise is sent at once.
			who.MemberRole, who.PresenceEvents = open.MemberRole, open.PresenceEvents
			admitted := who
			now.Store(&admitted)
			view, viewGroups = viewer(ctx, last), fluidNamesGroups(last)
			if _, key, ok := fluidPersonalView(last, view); ok && (key.view != sentKey.view || who.MemberRole != sentRole) {
				if !snapshot(last, false) || out.Flush() != nil {
					return
				}
			}
			continue
		case play := <-page.Plays:
			// Those waiting behind it go with one read of the surface.
			for plays = append(plays, play); len(page.Plays) > 0; {
				plays = append(plays, <-page.Plays)
			}
		case <-poll.C:
		}
		// The poll reads the page's row only, as its owner: a member's
		// membership is checked on the recheck tick above (OpenExposureAs),
		// not twice a second through the member list (RFC IH §6.3).
		cur, err := x.x.ExposureState(ctx, p.TenantID, e.UserID, e.ID)
		if err != nil {
			continue
		}
		if !cur.Live() || cur.FluidTree == nil {
			send(last, true)
			return
		}
		treeMoved, dataMoved := *cur.FluidTree != last, storedText(cur.FluidData) != lastData
		designMoved := storedText(cur.FluidDesign) != lastDesign
		// A park or an adoption redraws the shell's away band (RFC IH
		// §6.13.3), whether or not the tree moved.
		awayMoved := cur.Parked() != away
		away = cur.Parked()
		// Presence goes on the channels of the surface as it is now: a park
		// or an adoption moves them (RFC IH §6.13.2).
		who.OwnerState, who.PresenceEvents = cur.OwnerState, cur.PresenceEvents
		if time.Since(seenAt) >= workspacelink.PresenceEvery {
			presence(ctx, who, presenceHere)
			seenAt = time.Now()
		}
		if treeMoved && !viewGroups {
			// The agent's first node for a group: read the person's groups
			// now, so a member of it is sent the node on this poll.
			if fluidNamesGroups(*cur.FluidTree) {
				view, viewGroups = viewer(ctx, *cur.FluidTree), true
			}
		}
		if treeMoved && !awayMoved {
			// A change only of what is hidden from this person is not
			// sent: their page would see a revision move with nothing in it.
			if _, key, ok := fluidPersonalView(*cur.FluidTree, view); ok && hiddenOnlyChange(sentKey, lastKey, key) {
				last, lastKey, treeMoved = *cur.FluidTree, key, false
			}
		}
		if treeMoved || dataMoved || designMoved || awayMoved {
			if treeMoved || awayMoved {
				last = *cur.FluidTree
				if !snapshot(last, false) {
					return
				}
			}
			if dataMoved {
				lastData = storedText(cur.FluidData)
				if !data(cur.FluidData) {
					return
				}
			}
			if designMoved {
				lastDesign = storedText(cur.FluidDesign)
				if !design(cur.FluidDesign) {
					return
				}
			}
			if out.Flush() != nil {
				return
			}
			quiet = time.Now()
			continue
		}
		if time.Since(quiet) >= fluidStreamKeepAlive {
			if _, err := io.WriteString(out, ": keep-alive\n\n"); err != nil || out.Flush() != nil {
				return
			}
			quiet = time.Now()
		}
	}
}

// fluidPicture serves a picture of the workspace for an image node's file:
// only a picture's extension, no dot-file, nothing past the bound, read
// through the workspace's worker (which confines the path to the
// workspace). It is served as the picture it is, never as a document that
// could run a script.
func fluidPicture(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, escaped string) {
	rel, err := url.PathUnescape(escaped)
	// A member loads only a picture the tree names (RFC IH D15): the
	// workspace is the owner's, not a member's to browse.
	if err != nil || !fluid.PicturePath(rel) || !fluidMemberMayShow(e, rel) {
		http.Error(w, "no such picture", http.StatusNotFound)
		return
	}
	reader, ok := x.x.(pictureReader)
	if !ok {
		http.Error(w, "no such picture", http.StatusNotFound)
		return
	}
	var buf bytes.Buffer
	if _, err := reader.GetFileRow(r.Context(), row, workspace.GetArgs{Path: rel}, &buf, fluid.MaxPicture); err != nil {
		http.Error(w, "no such picture", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", fluid.PictureTypes[strings.ToLower(path.Ext(rel))])
	h.Set("Content-Security-Policy", fluidPicturePolicy)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(buf.Bytes())
	}
}

// fluidPost takes the person's event or bound input from the surface's
// page, checks it against the tree, and publishes it as theirs.
func (s *Server) fluidPost(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, p auth.Principal, rest string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fluidAnswer(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	// The page's own fetch sends JSON; a form cannot, without a preflight.
	if mediaType(r.Header.Get("Content-Type")) != "application/json" {
		fluidAnswer(w, http.StatusUnsupportedMediaType, map[string]any{"error": "unsupported_media_type"})
		return
	}
	h := s.fluidLink
	if h == nil {
		fluidAnswer(w, http.StatusServiceUnavailable, map[string]any{"error": "link_off"})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, fluid.MaxCommandBytes))
	if err != nil {
		fluidAnswer(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "too_large"})
		return
	}
	// RFC IH §6.3: the one gate a viewer's post is refused at, before
	// anything below reads the tree, publishes or writes.
	if !fluidPostGate(w, e, rest, raw) {
		return
	}
	stored, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		slog.WarnContext(r.Context(), "fluid surface: the stored tree is unreadable", "exposure_id", e.ID, "err", err)
		fluidAnswer(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable"})
		return
	}
	person, err := fluidPersonOf(r.Context(), x.x, e, p)
	if err != nil {
		slog.WarnContext(r.Context(), "fluid surface: cannot read whether the surface is shared", "exposure_id", e.ID, "err", err)
		fluidAnswer(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable"})
		return
	}
	// Every post is checked against the tree as this person sees it (RFC
	// IH §6.4): an event on a node hidden from them is the 409 stale of a
	// node the tree does not have, its labels and bound input the same.
	viewer := fluidViewerOf(r.Context(), x, e, p, stored)
	tree := fluid.VisibleTree(stored, viewer)
	if e.Parked() {
		// A parked surface's workspace declares nothing: its posts are
		// published on its own kept channels, queued for the run that
		// adopts it (RFC IH §6.13.4).
		var ok bool
		if row, ok = parkedRow(x, row); !ok {
			fluidAnswer(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable"})
			return
		}
	}
	if rest == fluidErrorPath {
		s.fluidErrorPost(w, r, e, row, tree, raw, person)
		return
	}
	if rest == fluidEventPath {
		fluidPublishAnswer(w, s.fluidEvent(r.Context(), fluidEventIn{x: x, e: e, row: row, stored: stored, tree: tree, viewer: viewer,
			person: person, claimer: p.Subject, raw: raw, starter: &p}))
		return
	}
	var channel string
	var body []byte
	switch rest {
	case fluidComponentEventPath:
		channel, body, err = fluidComponentMessage(tree, raw)
	case fluidStatePath:
		if e.IsMember() {
			// A member's state is their own (RFC IH §6.5): merged into
			// and kept on their own channel, never the owner's.
			channel, body, err = fluidStateMessage(tree, raw, s.fluidMemberStoredState(r.Context(), row, e.ID, p.Subject))
			break
		}
		channel, body, err = fluidStateMessage(tree, raw, s.fluidStoredState(r.Context(), row, p.Subject))
	default:
		fluidAnswer(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	if a, refused := fluidMessageRefusal(err); refused {
		fluidPublishAnswer(w, a)
		return
	}
	ctx := r.Context()
	if e.Parked() && channel == fluid.ChannelEvents && parkedQueueFull(ctx, x, e) {
		fluidPublishAnswer(w, fluidQueueFull())
		return
	}
	switch {
	case rest == fluidComponentEventPath:
		// A component's event: published as the component's, never the
		// person's, and it prepares no reaction (RFC HM Amendment 3).
		fluidPublishAnswer(w, h.PublishComponentAs(ctx, row, channel, body, person))
	case e.IsMember():
		fluidPublishAnswer(w, h.PublishMemberState(ctx, row, e.ID, body, person))
	default:
		fluidPublishAnswer(w, h.PublishPersonAs(ctx, row, channel, body, person, nil))
	}
}

// withAnswerField adds key: value to a publish's JSON answer.
func withAnswerField(body []byte, key, value string) []byte {
	var out map[string]any
	if json.Unmarshal(body, &out) != nil || out == nil {
		out = map[string]any{}
	}
	out[key] = value
	b, err := json.Marshal(out)
	if err != nil {
		return body
	}
	return b
}

// fluidErrorPost takes an error the page hit while drawing a revision of the
// surface (RFC IE §4.6), {rev, message}, and publishes a notice of it on
// input as the runtime's, never as the person's: the person did nothing.
// The notice's text is the runtime's; the page's is kept on the record. One per
// revision of each surface, and SurfaceErrorsPerMinute a minute, held by
// the core whatever the page does. Nothing wakes for it.
func (s *Server) fluidErrorPost(w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, tree fluid.Tree, raw []byte, person workspacelink.SurfacePerson) {
	var in struct {
		Rev     *int   `json:"rev"`
		Message string `json:"message"`
	}
	if err := decodeFluidStrict(raw, &in); err != nil {
		fluidAnswer(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_event", "detail": err.Error()})
		return
	}
	// A revision above the stored one is one the page never drew. It is
	// checked as the stored revision, never refused (a refusal would let a
	// page probe how far the stored tree has moved, RFC IH §6.4), and then
	// dropped: published, it would be recorded as a revision reported and
	// swallow a real error of a revision the person's page did draw.
	drawn := true
	if in.Rev != nil && *in.Rev > tree.Rev {
		rev := tree.Rev
		in.Rev, drawn = &rev, false
	}
	body, err := json.Marshal(fluid.Message{Fluid: fluid.Version, Kind: fluid.KindError, Rev: in.Rev, Message: in.Message})
	if err == nil {
		err = fluid.CheckMessage(tree, fluid.ChannelInput, body)
	}
	if err != nil {
		fluidAnswer(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_event", "detail": err.Error()})
		return
	}
	ctx := r.Context()
	// The answer the page sees depends on neither whether the report is
	// published nor why not: the gates and buckets are spent first, and a
	// report dropped (a revision never drawn, or one already reported) is
	// answered as one published. Otherwise a repeated too-high rev, answered
	// "already" until a change hidden from the person moved the stored
	// revision, would tell them the moment it landed.
	if a, refused := s.fluidLink.AdmitSurfaceError(person, row, e.ID); refused {
		fluidPublishAnswer(w, a)
		return
	}
	reported := func() { fluidAnswer(w, http.StatusAccepted, map[string]any{"reported": true}) }
	// The record is read whether or not the report can be published, so a
	// dropped report takes about as long to answer as one published.
	last, seen := s.fluidLastError(ctx, row, e.ID, person)
	if !drawn {
		reported()
		return
	}
	if seen && last.Rev >= *in.Rev {
		// This revision's error is already reported, or a later one is:
		// once is enough, and an older revision is not cycled again.
		reported()
		return
	}
	// What goes out under the runtime's name is the runtime's own words: the
	// page's text could be written by hand in the person's browser, and the
	// loop's trusted line would vouch for it as the runtime's. The page's
	// text is kept only on the record, which op=state returns fenced.
	notice, err := json.Marshal(fluid.Message{Fluid: fluid.Version, Kind: fluid.KindError, Rev: in.Rev,
		Message: fmt.Sprintf("the page could not draw revision %d; Surface op=state reports what it said as last_error", *in.Rev)})
	if err != nil {
		fluidAnswer(w, http.StatusInternalServerError, map[string]any{"error": "internal"})
		return
	}
	a := s.fluidLink.PublishAdmittedSurfaceError(ctx, row, e.ID, fluid.ChannelInput, notice, *in.Rev, in.Message, person)
	switch {
	case a.Status == http.StatusAccepted:
		reported()
	case a.Status == http.StatusTooManyRequests:
		// The input channel's own rate refused the runtime's notice. The
		// page ignores the answer, and answering 429 here, where a dropped
		// report gets 202, would tell it which reports were published.
		slog.WarnContext(ctx, "fluid surface: a render error's notice was refused by the input channel's rate; not published", "exposure_id", e.ID)
		reported()
	default:
		fluidPublishAnswer(w, a)
	}
}

// fluidLastError is the surface's last recorded render error, when one is
// recorded for exposure and can be read.
func (s *Server) fluidLastError(ctx context.Context, row store.WorkspaceRow, exposure string, person workspacelink.SurfacePerson) (workspacelink.SurfaceError, bool) {
	p, ok := s.fluidLink.Store.(statePeeker)
	if !ok {
		return workspacelink.SurfaceError{}, false
	}
	// A member's reports are their own (RFC IH): one member's never stands
	// for the owner's, nor the owner's for a member's.
	msgs, err := p.ChannelPeek(ctx, row.TenantID, wsspec.StoredName(row.ID, workspacelink.SurfaceErrorRecordChannel(exposure, person)), store.MemoryScopeTenant, "", "", 1)
	if err != nil {
		return workspacelink.SurfaceError{}, false
	}
	return workspacelink.LastSurfaceError(msgs, exposure)
}

// fluidDesignWriter stores a surface's design by compare-and-set: the
// writer of the person's theme switch (RFC HM Amendment 4, §A4.5). The
// tree writer SetFluidIntake takes is the store, which is one too.
type fluidDesignWriter interface {
	WorkspaceExposureSetDesign(ctx context.Context, tenantID, id string, from, to *string) (bool, error)
}

// fluidThemePick is the person's pick on a theme switch: the design with
// their theme, to store by compare-and-set once the event has passed the
// link's every check and gate, as a prepared reaction is.
type fluidThemePick struct {
	designs  fluidDesignWriter
	tenantID string
	exposure string
	from, to *string
	applied  bool
	// personal is a member's pick: theirs alone, never stored (RFC IH D6).
	personal bool
}

// fluidThemePickOf is the theme pick of the event in body when its node is
// a theme switch; nil, nil for any other event. The pick is held to the
// switch's themes and to the stored design (or auto): a surface with no
// design, or a theme it lacks, is refused, and nothing is published.
func (s *Server) fluidThemePickOf(e store.WorkspaceExposure, row store.WorkspaceRow, tree fluid.Tree, body []byte) (*fluidThemePick, error) {
	var m fluid.Message
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	if _, ok := fluid.ThemeSwitchNode(tree, m.Node); !ok {
		return nil, nil
	}
	if e.FluidDesign == nil {
		return nil, errors.New("the surface has no design to switch the theme of")
	}
	cur, err := fluid.ParseDesignState([]byte(*e.FluidDesign))
	if err != nil {
		return nil, errors.New("the surface's design is unreadable")
	}
	var theme string
	if err := json.Unmarshal(m.Value, &theme); err != nil {
		return nil, errors.New("a theme switch sends a theme name")
	}
	next, err := fluid.PersonTheme(tree, m.Node, cur, theme)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}
	to := string(b)
	designs, _ := s.fluidTrees.(fluidDesignWriter)
	return &fluidThemePick{designs: designs, tenantID: row.TenantID, exposure: e.ID, from: e.FluidDesign, to: &to}, nil
}

// apply stores the person's theme, just before the event is written. A pick
// that loses the compare-and-set to the agent's own change of the design is
// skipped: the agent's later write wins, and the event is still the
// person's and is written.
func (p *fluidThemePick) apply(ctx context.Context) (workspacelink.Answer, bool) {
	p.store(ctx)
	return workspacelink.Answer{}, false
}

func (p *fluidThemePick) store(ctx context.Context) {
	if p.designs == nil {
		slog.DebugContext(ctx, "fluid surface: no design writer; the theme pick is skipped", "exposure_id", p.exposure)
		return
	}
	ok, err := p.designs.WorkspaceExposureSetDesign(ctx, p.tenantID, p.exposure, p.from, p.to)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "fluid surface: the person's theme could not be stored; skipped", "exposure_id", p.exposure, "err", err)
	case !ok:
		slog.DebugContext(ctx, "fluid surface: the design moved before the person's theme was stored; skipped", "exposure_id", p.exposure)
	default:
		p.applied = true
	}
}

// answer adds whether the theme was stored, so the page that drew it at
// once goes back to the stored design when it was not.
func (p *fluidThemePick) answer(body []byte) []byte {
	var out map[string]any
	if json.Unmarshal(body, &out) != nil || out == nil {
		out = map[string]any{}
	}
	out["theme"] = "skipped"
	switch {
	case p.personal:
		out["theme"] = "personal"
	case p.applied:
		out["theme"] = "applied"
	}
	b, err := json.Marshal(out)
	if err != nil {
		return body
	}
	return b
}

// fluidPublishAnswer writes the link's answer to a publish back to the page.
func fluidPublishAnswer(w http.ResponseWriter, a workspacelink.Answer) {
	if a.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(a.RetryAfter))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.Status)
	// #nosec G705 -- the link's own JSON answer (a message id or a refusal), re-encoded by encoding/json with the reaction's outcome, served as application/json under the exposure route's nosniff and sandbox policy
	_, _ = w.Write(a.Body)
}

// fluidReactionTimeout bounds a reacted event's tree write and publish,
// which outlive the request.
const fluidReactionTimeout = 10 * time.Second

// fluidReaction is the prepared reaction of one event (RFC HM Amendment 3).
type fluidReaction struct {
	trees     fluidTreeWriter
	limits    fluid.Limits
	tenantID  string
	exposure  string
	node, evt string
	// from is the stored tree the event was checked against, as stored;
	// tree is the same, as read (the whole of it, not one person's view).
	from    *string
	tree    fluid.Tree
	applied bool
	// closeDialog is whether a dialog's dismiss closes it in the stored
	// tree (D30), or only on the person's page (RFC IH D7).
	closeDialog bool
	// quiet is a reaction the person's view does not hold: the answer
	// says nothing of it (fluidCommit.quiet).
	quiet bool
}

// fluidReactionOf is the prepared reaction of the event in body, when its
// node's entry carries one; nil otherwise. The patch is worked out and
// stored only once the event has passed the link's every check and gate
// (apply, run by PublishPersonAfter): a refused or throttled event never
// moves the tree, costs no patch, and nothing has to be put back.
//
// The event was checked against the person's view, so its node is one they
// see; the reaction is read from, and applied to, the stored tree, which is
// everyone's: the view may hold the node without a then that would show
// them a hidden node (fluid.VisibleTree).
func (s *Server) fluidReactionOf(e store.WorkspaceExposure, row store.WorkspaceRow, stored fluid.Tree, body []byte, closeDialog bool) *fluidReaction {
	var m fluid.Message
	if err := json.Unmarshal(body, &m); err != nil || !fluid.HasReaction(stored, m.Node, m.Name) {
		return nil
	}
	if !closeDialog && !fluid.HasThen(stored, m.Node, m.Name) {
		// A dialog's dismiss with no then, closed on the person's page
		// only: nothing to apply.
		return nil
	}
	return &fluidReaction{trees: s.fluidTrees, limits: s.fluidLimits, tenantID: row.TenantID, exposure: e.ID,
		node: m.Node, evt: m.Name, from: e.FluidTree, tree: stored, closeDialog: closeDialog}
}

// apply stores the reacted tree by compare-and-set, just before the event
// is written: the agent the event wakes then reads the tree the person
// already sees, and the stream sends it to the page. A reaction that no
// longer applies, or loses the compare-and-set to the agent's own change,
// is skipped; the event is still the person's and is written. One event
// applies its reaction once.
func (re *fluidReaction) apply(ctx context.Context) (workspacelink.Answer, bool) {
	re.store(ctx)
	return workspacelink.Answer{}, false
}

func (re *fluidReaction) store(ctx context.Context) {
	if re.trees == nil {
		slog.DebugContext(ctx, "fluid surface: no tree writer; the prepared reaction is skipped", "exposure_id", re.exposure)
		return
	}
	next, reacted, err := fluid.ReactAs(re.tree, re.node, re.evt, re.limits, re.closeDialog)
	if err != nil || !reacted {
		slog.DebugContext(ctx, "fluid surface: a prepared reaction no longer applies; skipped", "exposure_id", re.exposure, "node", re.node, "event", re.evt, "err", err)
		return
	}
	stored, err := json.Marshal(next)
	if err != nil {
		return
	}
	text := string(stored)
	ok, err := re.trees.WorkspaceExposureSetTree(ctx, re.tenantID, re.exposure, re.from, &text)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "fluid surface: the prepared reaction could not be stored; skipped", "exposure_id", re.exposure, "node", re.node, "event", re.evt, "err", err)
		return
	case !ok:
		slog.DebugContext(ctx, "fluid surface: the tree moved before the prepared reaction was stored; skipped", "exposure_id", re.exposure, "node", re.node, "event", re.evt)
		return
	}
	re.applied = true
}

// answer adds to the publish's answer whether the reaction was applied, so
// a page that showed it ahead of the stream knows to go back when it was
// not.
func (re *fluidReaction) answer(body []byte) []byte {
	if re.quiet {
		return body
	}
	var out map[string]any
	if json.Unmarshal(body, &out) != nil || out == nil {
		out = map[string]any{}
	}
	out["reaction"] = "skipped"
	if re.applied {
		out["reaction"] = "applied"
	}
	b, err := json.Marshal(out)
	if err != nil {
		return body
	}
	return b
}

// fluidEventMessage builds the message of an event the page posted,
// {node, name, value?, tz?}, placed on events or input by the node's wake
// and checked against the tree. tz, the page's zone beside a date_input's
// value, travels as the message's own field and never becomes the value.
// A bound list's or table's event names a row of the stored data model
// (RFC HM D31), so the node is checked with its rows read from storedData,
// as the page drew them; an unreadable model leaves the tree's own rows.
func fluidEventMessage(tree fluid.Tree, storedData *string, raw []byte) (string, []byte, error) {
	var in struct {
		Node  string          `json:"node"`
		Name  string          `json:"name"`
		Value json.RawMessage `json:"value,omitempty"`
		TZ    string          `json:"tz,omitempty"`
		// SeenRev is the revision the page drew (RFC IH §6.7).
		SeenRev *int `json:"seen_rev,omitempty"`
	}
	if err := decodeFluidStrict(raw, &in); err != nil {
		return "", nil, err
	}
	_, custom, err := fluid.NodeComponent(tree, in.Node)
	if err != nil {
		return "", nil, err
	}
	if custom {
		// The core's page posts a component's event only to
		// ./_fluid/component-event: one here is not the page's, and would
		// be published as the person's.
		return "", nil, errFluidComponentEvent
	}
	if storedData != nil {
		if d, err := fluid.ParseData([]byte(*storedData)); err == nil {
			tree = fluid.HeldRows(tree, d, in.Node)
		}
	}
	return fluid.EventMessageSeen(tree, in.Node, in.Name, in.Value, in.TZ, in.SeenRev)
}

// Refusals of an event posted on the other kind's path.
var (
	errFluidComponentEvent = errors.New("a custom component's events are taken only from its own frame, on ./_fluid/component-event")
	errFluidNotComponent   = errors.New("the node is not a custom component")
)

// statePeeker reads a surface's stored state: the link's store, which is
// the runtime's own and has it.
type statePeeker interface {
	ChannelPeek(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, fromCursor string, limit int) ([]store.ChannelMessage, error)
}

// fluidStoredState is the surface's stored state message, when subject
// published it; nil for none, for one another subject published, or when
// it cannot be read: the post then stands alone. The merged message is
// published as subject's, so what it carries over must be theirs: another
// principal's input is never republished as this person's.
func (s *Server) fluidStoredState(ctx context.Context, row store.WorkspaceRow, subject string) []byte {
	p, ok := s.fluidLink.Store.(statePeeker)
	if !ok {
		return nil
	}
	msgs, err := p.ChannelPeek(ctx, row.TenantID, wsspec.StoredName(row.ID, fluid.ChannelState), store.MemoryScopeTenant, "", "", 50)
	if err != nil {
		slog.WarnContext(ctx, "fluid surface: the stored state is unreadable; the post stands alone", "workspace_id", row.ID, "err", err)
		return nil
	}
	if len(msgs) == 0 {
		return nil
	}
	last := msgs[len(msgs)-1]
	if last.PublishedByUserID != wsspec.PersonPublisher(subject) {
		return nil
	}
	return last.Payload
}

// fluidStateMessage builds the state message of the page's bound input and
// host context, {local?, host?}, merged into the stored state prev (a half
// the post leaves out is kept, fluid.MergeState) and checked against the
// tree. Two posts at once may both read the same prev; the later write
// wins, which loses at most the other's half until its next post.
func fluidStateMessage(tree fluid.Tree, raw, prev []byte) (string, []byte, error) {
	var in fluidStatePost
	if err := decodeFluidStrict(raw, &in); err != nil {
		return "", nil, err
	}
	rev := tree.Rev
	st := fluid.MergeState(tree, prev, fluid.State{Fluid: fluid.Version, Rev: &rev, Local: in.Local, Host: in.Host})
	body, err := json.Marshal(st)
	if err != nil {
		return "", nil, err
	}
	return fluid.ChannelState, body, fluid.CheckMessage(tree, fluid.ChannelState, body)
}

// decodeFluidStrict reads the page's post: one JSON object, no unknown key.
// The message published is rebuilt from what was decoded, never the post
// as sent, and CheckMessage refuses a key written twice in it.
func decodeFluidStrict(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("the post is not the page's event: " + err.Error())
	}
	return nil
}

func fluidAnswer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// mediaType is a Content-Type's media type, lower-cased, without parameters.
func mediaType(ct string) string {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return ""
	}
	return mt
}
