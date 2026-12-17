package http

// workspace_exposure_persist.go — a FluidUI surface that outlives its run
// (RFC IH §6.13, P4a), over HTTP.
//
//   - A parked surface is served as last drawn: its pictures and component
//     scripts from the copies its park made (D24), its map tiles from the
//     cache alone, its people's posts checked against the stored tree and
//     queued on its own channels for the run that adopts it, at most
//     lifecycle.SurfaceQueueMax events (429 queue_full past it, D27). No
//     request reaches its workspace or uses a credential (§6.13.7).
//   - GET /v1/workspaces/exposures?persistent=true lists the caller's own
//     persistent surfaces, live or parked.
//   - DELETE /v1/workspaces/exposures/{id} closes a page: its owner, or an
//     operator of its tenant (D28). PATCH changes a persistent surface's
//     on_event or takes persistence back: its owner alone.
//
// The tenant is always the caller's principal's, never the request's, and
// every refusal of who may is the unknown id's 404.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// surfacePersistence is what serving and managing a persistent surface
// needs of the workspace bookkeeping (lifecycle.Manager).
type surfacePersistence interface {
	PersistLimits() lifecycle.PersistLimits
	QueuedEvents(ctx context.Context, e store.WorkspaceExposure) (int, error)
	SurfaceAsset(ctx context.Context, e store.WorkspaceExposure, rel string) (store.WorkspaceExposureAsset, error)
	CloseExposureAs(ctx context.Context, tenantID, userID, id string, operator bool) error
	UpdatePersistAs(ctx context.Context, tenantID, userID, id string, onEvent *string, off bool, starter *store.WorkspaceSurfaceStarter) (store.WorkspaceExposure, error)
}

// persistenceOf is the bookkeeping's persistence, or nil on a server whose
// bookkeeping keeps none (a test's).
func (x *exposureHandler) persistenceOf() surfacePersistence {
	p, _ := x.x.(surfacePersistence)
	return p
}

// parkedRow is the row a parked surface's posts publish against: its
// workspace declares nothing while parked, so the surface's own channels
// stand in, held to their usual bounds with events kept as long as the
// page lives (D27). ok is false when the bookkeeping keeps no persistence.
func parkedRow(x *exposureHandler, row store.WorkspaceRow) (store.WorkspaceRow, bool) {
	p := x.persistenceOf()
	if p == nil {
		return row, false
	}
	decl, err := workspacelink.ParkedSurfaceChannels(p.PersistLimits().IdleClose)
	if err != nil {
		return row, false
	}
	row.Channels = &decl
	return row, true
}

// parkedQueueFull reports whether parked surface e's events wait at their
// bound: a further one is refused rather than the oldest dropped (D27). A
// count that cannot be read refuses too.
func parkedQueueFull(ctx context.Context, x *exposureHandler, e store.WorkspaceExposure) bool {
	p := x.persistenceOf()
	if p == nil {
		return true
	}
	n, err := p.QueuedEvents(ctx, e)
	if err != nil {
		slog.WarnContext(ctx, "fluid surface: cannot count a parked surface's queued events", "exposure_id", e.ID, "err", err)
		return true
	}
	return n >= lifecycle.SurfaceQueueMax
}

// fluidParkedFile serves a parked surface's picture or component script
// from the copy its park made (D24): the workspace is never read. One the
// park did not copy is the missing file's 404.
func fluidParkedFile(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, rel, policy string) {
	p := x.persistenceOf()
	if p == nil {
		http.Error(w, "no such file", http.StatusNotFound)
		return
	}
	a, err := p.SurfaceAsset(r.Context(), e, rel)
	if err != nil {
		http.Error(w, "no such file", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", a.MediaType)
	h.Set("Content-Security-Policy", policy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(a.Bytes)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		// #nosec G705 -- a copy of a picture or component script the tree named, served under its own sandbox policy with nosniff, as the workspace's file was
		_, _ = w.Write(a.Bytes)
	}
}

// persistentState is the part of a page's state that a persistent surface
// adds, for its owner.
type persistentState struct {
	OwnerState   string     `json:"owner_state"`
	OnEvent      string     `json:"on_event,omitempty"`
	ParkedSince  *time.Time `json:"parked_since,omitempty"`
	QueuedEvents *int       `json:"queued_events,omitempty"`
	// StarterState says, for an on_event start surface, whether a member's
	// event would start a run as the owner now (ok), or not (stale: the
	// identity recorded for starts no longer stands, or the agent could not
	// adopt; unknown: it could not be read). StarterReason is the refusal
	// reason a start would be audited with, StarterFix what the owner does
	// about it. Absent for a queue surface.
	StarterState  string `json:"starter_state,omitempty"`
	StarterReason string `json:"starter_reason,omitempty"`
	StarterFix    string `json:"starter_fix,omitempty"`
}

// What a persistent surface's starter_state says.
const (
	starterStateOK      = "ok"
	starterStateStale   = "stale"
	starterStateUnknown = "unknown"
)

// starterFixes says what the owner does about a starter refused for a reason.
var starterFixes = map[string]string{
	surfaceRefusedNoStarter: `No identity to start runs as is recorded: PATCH the surface with {"on_event":"start"} ` +
		`using your own credential, or let a run of yours adopt it (Surface op=adopt) or persist it again.`,
	surfaceRefusedTokenGone: `The credential recorded for starts no longer signs in (rotated, retired, expired or removed): ` +
		`PATCH the surface with {"on_event":"start"} using your current credential, or let a run of yours adopt it.`,
	surfaceRefusedOwnerInactive: "Your account is not active; an operator must reactivate it.",
	surfaceRefusedUnknownAgent:  "The surface's agent no longer exists: restore its definition.",
	surfaceRefusedNotAllowed: "The surface's agent can no longer adopt it: its definition needs the workspace grants " +
		"open, durable, link, expose, surface and surface_persist, and the Workspace and Surface tools.",
	surfaceRefusedUnavailable: "The owner's standing could not be read; try again.",
}

// starterState fills ps's starter fields for e, an on_event start surface
// of the caller's own, from the standing a start would read now
// (surfaceOwnerStanding): what an owner needs to see why their members'
// events start nothing, before any of them taps.
func (s *Server) starterState(ctx context.Context, e store.WorkspaceExposure, ps *persistentState) {
	rec, ok := store.ParsePersist(e.Persist)
	if !ok || !e.Live() || rec.OnEvent != store.SurfaceOnEventStart {
		return
	}
	why := surfaceRefusedNoStarter
	if rec.Starter != nil {
		_, why = s.surfaceOwnerStanding(ctx, lifecycle.SurfaceStart{TenantID: e.TenantID, UserID: e.UserID,
			Agent: rec.Agent, Starter: *rec.Starter})
	}
	switch why {
	case "":
		ps.StarterState = starterStateOK
		return
	case surfaceRefusedUnavailable:
		ps.StarterState = starterStateUnknown
	default:
		ps.StarterState = starterStateStale
	}
	ps.StarterReason, ps.StarterFix = why, starterFixes[why]
}

// ownerPersistentState is what a persistent surface adds to its owner's
// read of it, nil for any other page or caller.
func (s *Server) ownerPersistentState(ctx context.Context, e store.WorkspaceExposure) *persistentState {
	pers := s.exposures.persistenceOf()
	if pers == nil || !e.IsPersistent() || e.IsMember() {
		return nil
	}
	ps := persistentStateOf(e)
	if e.Parked() {
		if n, err := pers.QueuedEvents(ctx, e); err == nil {
			ps.QueuedEvents = &n
		}
	}
	s.starterState(ctx, e, &ps)
	return &ps
}

// handlePersistentExposureList serves GET
// /v1/workspaces/exposures?persistent=true: the caller's own persistent
// surfaces, live or parked, each with its owner state, its on_event, when it
// parked, how many events wait for a run and, for on_event start, whether a
// member's event would start one now (starter_state).
func (s *Server) handlePersistentExposureList(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	type row struct {
		exposureState
		persistentState
	}
	out := []row{}
	list, err := s.exposures.x.UserExposures(r.Context(), p.TenantID, p.Subject)
	if err != nil {
		slog.WarnContext(r.Context(), "workspace exposure: cannot list the caller's persistent surfaces", "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "the pages cannot be listed now")
		return
	}
	for _, e := range list {
		if ps := s.ownerPersistentState(r.Context(), e); ps != nil {
			out = append(out, row{s.exposures.stateOf(e), *ps})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"exposures": out})
}

func persistentStateOf(e store.WorkspaceExposure) persistentState {
	rec, _ := store.ParsePersist(e.Persist)
	return persistentState{OwnerState: e.OwnerState, OnEvent: rec.OnEvent, ParkedSince: e.ParkedAt}
}

// writePersistError answers a lifecycle refusal of the close and patch
// routes.
func writePersistError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, lifecycle.ErrExposureNotFound):
		exposureStateNotFound(w)
	case errors.Is(err, lifecycle.ErrNotPersistent):
		writeJSONError(w, http.StatusConflict, "not_persistent", err.Error())
	case errors.Is(err, lifecycle.ErrPersistArgument):
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", err.Error())
	case errors.Is(err, lifecycle.ErrPersistLimit):
		writeJSONError(w, http.StatusConflict, "limit", err.Error())
	default:
		slog.WarnContext(r.Context(), "workspace exposure: cannot change the page", "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "the page cannot be changed now")
	}
}

// handleExposureClose serves DELETE /v1/workspaces/exposures/{id}: the page
// closed for good, reason closed, by its owner or an operator of its tenant
// (RFC IH D28: closing only narrows who reaches it). A member, another
// user and another tenant get the unknown id's 404.
func (s *Server) handleExposureClose(w http.ResponseWriter, r *http.Request) {
	p, ok := s.memberCaller(w, r)
	if !ok {
		return
	}
	pers := s.exposures.persistenceOf()
	if pers == nil {
		exposureStateNotFound(w)
		return
	}
	if err := pers.CloseExposureAs(r.Context(), p.TenantID, p.Subject, r.PathValue("id"), isTenantOperator(p)); err != nil {
		writePersistError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"exposure_id": r.PathValue("id"), "closed": true})
}

// exposurePatchBody bounds a PATCH's body: two small fields.
const exposurePatchBody = 4 << 10

// handleExposurePatch serves PATCH /v1/workspaces/exposures/{id} with
// {on_event} or {persist: false}: the owner's say over their persistent
// surface without a run (§6.13.7). Its owner alone.
func (s *Server) handleExposurePatch(w http.ResponseWriter, r *http.Request) {
	p, ok := s.memberCaller(w, r)
	if !ok {
		return
	}
	var body struct {
		OnEvent *string `json:"on_event"`
		Persist *bool   `json:"persist"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, exposurePatchBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || (body.OnEvent == nil && body.Persist == nil) || (body.Persist != nil && *body.Persist) ||
		(body.OnEvent != nil && body.Persist != nil) {
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", `the body must be {"on_event": "queue"}, {"on_event": "start"} or {"persist": false}`)
		return
	}
	pers := s.exposures.persistenceOf()
	if pers == nil {
		exposureStateNotFound(w)
		return
	}
	// on_event start records the owner's own identity, as their credential
	// carries it, as whom the runs their members' events start run as.
	gate := false
	if c := s.cfg(); c != nil {
		gate = c.Env.OperatorKeyRestriction
	}
	starter := tools.SurfaceStarter(r.Context(), gate)
	e, err := pers.UpdatePersistAs(r.Context(), p.TenantID, p.Subject, r.PathValue("id"), body.OnEvent, body.Persist != nil, starter)
	if err != nil {
		writePersistError(w, r, err)
		return
	}
	out := map[string]any{"exposure_id": e.ID, "persist": e.IsPersistent(), "state": exposureStateLive}
	if !e.Live() {
		out["state"], out["closed_reason"] = exposureStateClosed, e.ClosedReason
	}
	if rec, ok := store.ParsePersist(e.Persist); ok {
		out["on_event"] = rec.OnEvent
	}
	writeJSON(w, http.StatusOK, out)
}

// fluidParkedPicture is fluidPicture for a parked surface.
func fluidParkedPicture(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, escaped string) {
	rel, err := url.PathUnescape(escaped)
	if err != nil || !fluid.PicturePath(rel) || !fluidMemberMayShow(e, rel) {
		http.Error(w, "no such picture", http.StatusNotFound)
		return
	}
	fluidParkedFile(x, w, r, e, rel, fluidPicturePolicy)
}

// fluidParkedComponent is fluidComponentScript for a parked surface.
func fluidParkedComponent(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, escaped string) {
	file, err := url.PathUnescape(escaped)
	name, isJS := strings.CutSuffix(file, ".js")
	if err != nil || !isJS || !fluid.ValidComponentName(name) {
		http.Error(w, "no such component", http.StatusNotFound)
		return
	}
	tree, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil || !fluid.UsesComponent(tree, name) {
		http.Error(w, "no such component", http.StatusNotFound)
		return
	}
	fluidParkedFile(x, w, r, e, "components/"+name+".js", fluidComponentFilePolicy)
}

// userSurfaceCloser is the bookkeeping's close of a user's persistent
// surfaces (lifecycle.Manager.CloseUserSurfaces).
type userSurfaceCloser interface {
	CloseUserSurfaces(ctx context.Context, tenantID, subject string) error
}

// erasedSurfaceCloser is the erasure's close of a user's pages, with reason
// erased (lifecycle.Manager.CloseErasedUserSurfaces).
type erasedSurfaceCloser interface {
	CloseErasedUserSurfaces(ctx context.Context, tenantID, subject string) error
}

// closeUserSurfaces closes subject's persistent surfaces, as the user
// delete does before the row goes; none on a server that serves no pages.
func (s *Server) closeUserSurfaces(ctx context.Context, tenantID, subject string) error {
	if s.exposures == nil {
		return nil
	}
	c, ok := s.exposures.x.(userSurfaceCloser)
	if !ok {
		return nil
	}
	return c.CloseUserSurfaces(ctx, tenantID, subject)
}

// userPagesCloseTimeout bounds the close of a deleted user's pages that
// follows the delete, which runs past the request's own end.
const userPagesCloseTimeout = 30 * time.Second
