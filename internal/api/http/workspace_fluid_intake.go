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
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// A surface's own paths, beside its page's files.
const (
	fluidEventPath  = "/_fluid/event"
	fluidStatePath  = "/_fluid/state"
	fluidTreePath   = "/_fluid/tree"
	fluidStreamPath = "/_fluid/stream"
	fluidFilesPath  = "/_fluid/files/"
)

// The bounds of a surface's stream and pictures.
const (
	// fluidStreamPoll is how often an open stream reads the stored tree.
	fluidStreamPoll = 500 * time.Millisecond
	// fluidStreamKeepAlive is how long a quiet stream waits before a
	// comment keeps it open.
	fluidStreamKeepAlive = 15 * time.Second
	// fluidStreamLife bounds a stream when the operator sets no socket
	// lifetime; the page's EventSource opens another.
	fluidStreamLife = 4 * time.Hour
	// fluidMaxPicture bounds a picture of the workspace.
	fluidMaxPicture = 8 << 20
)

// fluidPictureTypes are the pictures a surface's page may show, by
// extension.
var fluidPictureTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml",
}

// fluidPicturePolicy keeps a picture from acting as a document: an SVG
// opened on its own runs no script and loads nothing.
const fluidPicturePolicy = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:"

// pictureReader reads a workspace's file for a surface's picture: the
// lifecycle manager's GetFileRow.
type pictureReader interface {
	GetFileRow(ctx context.Context, r store.WorkspaceRow, args workspace.GetArgs, out io.Writer, maxBytes int64) (int64, error)
}

// SetFluidIntake lets a surface's page publish the person's events through
// h, the link's handler (RFC HM Amendment 1). Boot wiring only, with the
// link; without it the posts are answered 503.
func (s *Server) SetFluidIntake(h *workspacelink.Handler) {
	s.fluidLink = h
}

// fluidSurface serves every path of a surface's exposure, and reports
// whether the exposure is a surface: anything else goes on to the
// workspace, as any page's requests do.
func (s *Server) fluidSurface(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, p auth.Principal, rest string, frame *frameAdmission) bool {
	if e.FluidTree == nil {
		return false
	}
	switch {
	case rest == fluidEventPath || rest == fluidStatePath:
		s.fluidPost(w, r, e, row, p, rest)
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		w.Header().Set("Allow", "GET, HEAD")
		fluidAnswer(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
	case rest == fluidTreePath:
		fluidTreeAnswer(w, *e.FluidTree, false)
	case rest == fluidStreamPath:
		fluidStream(x, w, r, e, p, frame)
	case strings.HasPrefix(rest, fluidFilesPath):
		fluidPicture(x, w, r, row, strings.TrimPrefix(rest, fluidFilesPath))
	default:
		b, ct, ok := shell.Asset(rest)
		if !ok {
			http.Error(w, "no such page", http.StatusNotFound)
			return true
		}
		h := w.Header()
		h.Set("Content-Type", ct)
		h.Set("Content-Security-Policy", shell.Policy)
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

// fluidSnapshot is what the page reads: the tree and its revision, and
// whether the surface has closed.
type fluidSnapshot struct {
	Fluid  int         `json:"fluid"`
	Rev    int         `json:"rev"`
	Tree   *fluid.Node `json:"tree"`
	Closed bool        `json:"closed"`
}

func snapshotOf(stored string, closed bool) (fluidSnapshot, error) {
	t, err := fluid.ParseTree([]byte(stored))
	if err != nil {
		return fluidSnapshot{}, err
	}
	return fluidSnapshot{Fluid: fluid.Version, Rev: t.Rev, Tree: t.Root, Closed: closed}, nil
}

func fluidTreeAnswer(w http.ResponseWriter, stored string, closed bool) {
	snap, err := snapshotOf(stored, closed)
	if err != nil {
		fluidAnswer(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	fluidAnswer(w, http.StatusOK, snap)
}

// fluidStream streams the surface's tree as server-sent events: at once,
// on every change, and when the surface closes, which ends the stream. A
// page that reconnects reads the whole tree again, so it misses nothing.
//
// It is held to what an open socket of the page is (serveSocket): it ends
// at the credential's own end, and every recheck it resolves the credential
// again (a token revoked, retired or expired, or a user disabled, ends it),
// opens the page again (closed, it ends) and, through a frame, checks the
// frame's life. Without those checks it is not opened.
func fluidStream(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, p auth.Principal, frame *frameAdmission) {
	if x.reauth == nil || x.expiry == nil {
		http.Error(w, "the page's stream cannot be checked on this server", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	send := func(stored string, closed bool) bool {
		snap, err := snapshotOf(stored, closed)
		if err != nil {
			return false
		}
		b, _ := json.Marshal(snap)
		if _, err := fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	life := fluidStreamLife
	if x.lim.SocketLifetime > 0 {
		life = x.lim.SocketLifetime
	}
	ctx, cancel := context.WithTimeout(r.Context(), life)
	defer cancel()
	last := *e.FluidTree
	if !send(last, false) {
		return
	}
	var credentialEnd <-chan time.Time
	if until := x.expiry(r); !until.IsZero() {
		t := time.NewTimer(time.Until(until))
		defer t.Stop()
		credentialEnd = t.C
	}
	recheck := time.NewTicker(x.recheckEvery())
	defer recheck.Stop()
	poll, quiet := time.NewTicker(fluidStreamPoll), time.Now()
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-credentialEnd:
			return
		case <-recheck.C:
			if cur, err := x.reauth(r); err != nil || cur.TenantID != p.TenantID || cur.Subject != p.Subject {
				return
			}
			open, _, err := x.x.OpenExposure(ctx, p.TenantID, p.Subject, e.ID)
			if err != nil {
				send(last, true)
				return
			}
			if frame != nil && !frame.validFor(open, time.Now()) {
				return
			}
			continue
		case <-poll.C:
		}
		cur, err := x.x.ExposureState(ctx, p.TenantID, p.Subject, e.ID)
		if err != nil {
			continue
		}
		if !cur.Live() || cur.FluidTree == nil {
			send(last, true)
			return
		}
		if *cur.FluidTree != last {
			last = *cur.FluidTree
			if !send(last, false) {
				return
			}
			quiet = time.Now()
			continue
		}
		if time.Since(quiet) >= fluidStreamKeepAlive {
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil || rc.Flush() != nil {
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
func fluidPicture(x *exposureHandler, w http.ResponseWriter, r *http.Request, row store.WorkspaceRow, escaped string) {
	rel, err := url.PathUnescape(escaped)
	if err != nil || !fluidPicturePath(rel) {
		http.Error(w, "no such picture", http.StatusNotFound)
		return
	}
	reader, ok := x.x.(pictureReader)
	if !ok {
		http.Error(w, "no such picture", http.StatusNotFound)
		return
	}
	var buf bytes.Buffer
	if _, err := reader.GetFileRow(r.Context(), row, workspace.GetArgs{Path: rel}, &buf, fluidMaxPicture); err != nil {
		http.Error(w, "no such picture", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", fluidPictureTypes[strings.ToLower(path.Ext(rel))])
	h.Set("Content-Security-Policy", fluidPicturePolicy)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(buf.Bytes())
	}
}

// fluidPicturePath reports whether rel names a picture a surface may show:
// a relative path, already clean, with a picture's extension and no
// dot-file or empty segment.
func fluidPicturePath(rel string) bool {
	if _, ok := fluidPictureTypes[strings.ToLower(path.Ext(rel))]; !ok {
		return false
	}
	if strings.Contains(rel, "\\") || path.Clean("/"+rel) != "/"+rel {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}

// fluidPost takes the person's event or bound input from the surface's
// page, checks it against the tree, and publishes it as theirs.
func (s *Server) fluidPost(w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, p auth.Principal, rest string) {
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
	tree, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		slog.WarnContext(r.Context(), "fluid surface: the stored tree is unreadable", "exposure_id", e.ID, "err", err)
		fluidAnswer(w, http.StatusServiceUnavailable, map[string]any{"error": "unavailable"})
		return
	}
	var channel string
	var body []byte
	if rest == fluidEventPath {
		channel, body, err = fluidEventMessage(tree, raw)
	} else {
		channel, body, err = fluidStateMessage(tree, raw, s.fluidStoredState(r.Context(), row, p.Subject))
	}
	switch {
	case errors.Is(err, fluid.ErrNoNode):
		// The page shows an older tree than the one stored: not the
		// person's mistake, so not an error they are shown.
		fluidAnswer(w, http.StatusConflict, map[string]any{"error": "stale", "detail": err.Error()})
		return
	case err != nil:
		fluidAnswer(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid_event", "detail": err.Error()})
		return
	}
	a := h.PublishPerson(r.Context(), row, channel, body, p.Subject)
	if a.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(a.RetryAfter))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.Status)
	_, _ = w.Write(a.Body)
}

// fluidEventMessage builds the message of an event the page posted,
// {node, name, value?}, placed on events or input by the node's wake and
// checked against the tree.
func fluidEventMessage(tree fluid.Tree, raw []byte) (string, []byte, error) {
	var in struct {
		Node  string          `json:"node"`
		Name  string          `json:"name"`
		Value json.RawMessage `json:"value,omitempty"`
	}
	if err := decodeFluidStrict(raw, &in); err != nil {
		return "", nil, err
	}
	channel, err := fluid.EventChannel(tree, in.Node, in.Name)
	if err != nil {
		return "", nil, err
	}
	rev := tree.Rev
	m := fluid.Message{Fluid: fluid.Version, Kind: fluid.KindEvent, Rev: &rev, Node: in.Node, Name: in.Name, Value: in.Value}
	body, err := json.Marshal(m)
	if err != nil {
		return "", nil, err
	}
	// The labels are looked up only for a value the check has passed, so
	// an oversized value is refused before any work is done on it.
	if err := fluid.CheckMessage(tree, channel, body); err != nil {
		return "", nil, err
	}
	m.Label, m.ValueLabel = fluid.EventLabels(tree, in.Node, in.Value)
	if m.Label == "" && m.ValueLabel == "" {
		return channel, body, nil
	}
	if body, err = json.Marshal(m); err != nil {
		return "", nil, err
	}
	return channel, body, nil
}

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
	var in struct {
		Local map[string]json.RawMessage `json:"local,omitempty"`
		Host  *fluid.Host                `json:"host,omitempty"`
	}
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
