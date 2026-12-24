package lifecycle

// A FluidUI surface that outlives its run (RFC IH §6.13, P4a). A surface
// on a durable workspace, made persistent by its agent, is not closed when
// its run ends or releases the workspace: its run is cleared and it parks,
// served as last drawn to its owner and members, its own channels kept with
// the events people post meanwhile. A later run of the same user and agent
// that opens the workspace adopts it and renders again.
//
// What a parked surface never does: read its workspace (the pictures and
// component scripts its tree names are copied into the core at the park,
// D24), run a feed (D30) or use a credential. A run that adopts it proves
// its grants again from its definition as it is then.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// PersistLimits is workspace.surface.persist, resolved (RFC IH §8).
type PersistLimits struct {
	Enabled bool
	// MaxPerUser bounds a user's live persistent surfaces; 0 is no bound.
	MaxPerUser int
	// IdleClose closes a persistent surface nobody used for this long; 0
	// is 7 days.
	IdleClose time.Duration
	// MaxAssetBytes bounds what one park copies; 0 is 16 MiB.
	MaxAssetBytes int64
	// MaxStartsPerHour bounds the runs a parked surface's events start
	// (on_event start), per surface; 0 is 6.
	MaxStartsPerHour int
}

// The defaults of a PersistLimits that names none (RFC IH D32).
const (
	defaultPersistIdleClose = 7 * 24 * time.Hour
	defaultPersistAssets    = 16 << 20
	defaultPersistStarts    = 6
	// SurfaceQueueMax is how many events wait on a parked surface's events
	// channel for a run to adopt it (D27): the channel's own bound, after
	// which the page is answered queue_full rather than the oldest dropped.
	SurfaceQueueMax = 256
	// maxComponentAsset bounds one component script a park copies, as the
	// route bounds one it serves.
	maxComponentAsset = 512 << 10
)

// SetSurfacePersist sets workspace.surface.persist. Boot wiring only.
func (m *Manager) SetSurfacePersist(l PersistLimits) {
	if l.IdleClose <= 0 {
		l.IdleClose = defaultPersistIdleClose
	}
	if l.MaxAssetBytes <= 0 {
		l.MaxAssetBytes = defaultPersistAssets
	}
	if l.MaxStartsPerHour <= 0 {
		l.MaxStartsPerHour = defaultPersistStarts
	}
	m.persist = l
}

// PersistLimits is workspace.surface.persist as set.
func (m *Manager) PersistLimits() PersistLimits { return m.persist }

// The refusals of a persistent surface's ops.
var (
	// ErrPersistOff: workspace.surface.persist is off.
	ErrPersistOff = errors.New("this runtime keeps no surface past its run (workspace.surface.persist.enabled is off)")
	// ErrPersistNotDurable: a surface outlives its run only on a durable
	// workspace (D23).
	ErrPersistNotDurable = errors.New("a surface outlives its run only on a durable workspace: open the workspace with lifetime durable")
	// ErrPersistLimit: the user keeps the most persistent surfaces they may.
	ErrPersistLimit = errors.New("your user keeps the most persistent surfaces it may (workspace.surface.persist.max_per_user); close one, or let one close")
	// ErrPersistArgument: an on_event the surface does not take.
	ErrPersistArgument = errors.New("invalid persist argument")
	// ErrSurfaceParked: the surface is parked; only op=adopt reaches it.
	ErrSurfaceParked = errors.New("the surface is parked, served as last drawn: adopt it with op=adopt before changing it")
	// ErrNoParkedSurface: the workspace shows no parked surface.
	ErrNoParkedSurface = errors.New("the workspace shows no parked surface")
	// ErrAdoptAgent: the parked surface is another agent's to adopt (D25).
	ErrAdoptAgent = errors.New("the parked surface was kept by another agent: only a run of that agent adopts it, and it stays parked and served")
	// ErrSurfaceChannelsParked: a declaration names a parked surface's
	// channel while no run has adopted it.
	ErrSurfaceChannelsParked = errors.New("the workspace keeps a parked surface whose channels are events, input and state: adopt it (Surface op=adopt) before declaring them")
	// ErrOwnerGone: the surface's owner no longer has the account the page
	// was opened under.
	ErrOwnerGone = errors.New("the surface's owner no longer has an account here")
	// ErrNotPersistent: the page is not a persistent surface.
	ErrNotPersistent = errors.New("the page is not a persistent surface")
)

// persistOnEvent checks an on_event an agent or the owner asks for: queue
// (the default, ""), or start (RFC IH P4b).
func persistOnEvent(v string) (string, error) {
	switch v {
	case "", store.SurfaceOnEventQueue:
		return store.SurfaceOnEventQueue, nil
	case store.SurfaceOnEventStart:
		return store.SurfaceOnEventStart, nil
	}
	return "", fmt.Errorf("%w: on_event %q: want queue or start", ErrPersistArgument, v)
}

// CheckOnEvent refuses an on_event a surface does not take, before
// anything opens.
func CheckOnEvent(v string) error {
	_, err := persistOnEvent(v)
	return err
}

// surfaceKeptChannels are the channels of surface id its park keeps,
// relative to its workspace's prefix: its own three and every member's
// state (§6.13.2). Everything else of the workspace goes, as at any park.
func surfaceKeptChannels(id string) []string {
	return append(slices.Clone(fluid.Channels), wsspec.MemberStatePrefix(id))
}

// surfaceListened are the surface's channels a run listens to: where a park
// records the run's cursor and an adoption goes on from.
var surfaceListened = []string{fluid.ChannelEvents, fluid.ChannelInput}

// PersistSurface makes the run's live surface e on its durable workspace r
// persistent, or with off takes that back (RFC IH §6.13.1). agent is the
// run's agent's name, the only one that may adopt it later. The caller has
// checked the grant. A record already there keeps its agent and time; only
// on_event changes.
func (m *Manager) PersistSurface(ctx context.Context, o Owner, r store.WorkspaceRow, e store.WorkspaceExposure, agent, onEvent string, off bool) (store.WorkspaceExposure, error) {
	if !off && !m.persist.Enabled {
		return store.WorkspaceExposure{}, ErrPersistOff
	}
	if o.IsPrincipal() {
		return store.WorkspaceExposure{}, ErrDurableOverMCP
	}
	// The one gate of a run's owner (ownerAlive), before anything else.
	if err := m.ownerAlive(ctx, o); err != nil {
		return store.WorkspaceExposure{}, err
	}
	if r.TenantID != o.TenantID || r.UserID != o.UserID || r.OwnerKind != store.WorkspaceOwnerRun || r.OwnerRunID != o.RunID ||
		e.WorkspaceID != r.ID || e.TenantID != r.TenantID || e.UserID != r.UserID || !e.Live() || e.FluidTree == nil {
		return store.WorkspaceExposure{}, ErrExposureNotFound
	}
	if r.Lifetime != store.WorkspaceLifetimeDurable {
		return store.WorkspaceExposure{}, ErrPersistNotDurable
	}
	if e.Parked() {
		return store.WorkspaceExposure{}, ErrSurfaceParked
	}
	mode, err := persistOnEvent(onEvent)
	if err != nil && !off {
		return store.WorkspaceExposure{}, err
	}
	if !off {
		// The owner must still have the account the page was opened
		// under; a fault reading it refuses the persist.
		if gone, err := m.ownerGone(ctx, e); err != nil {
			return store.WorkspaceExposure{}, err
		} else if gone {
			return store.WorkspaceExposure{}, ErrOwnerGone
		}
	}
	return m.writePersist(ctx, e, func(cur store.WorkspaceSurfacePersist, had bool) (*store.WorkspaceSurfacePersist, error) {
		if off {
			return nil, nil
		}
		if !had {
			cur = store.WorkspaceSurfacePersist{Agent: agent, PersistedAt: m.now().UTC(), PersistedBy: "run " + o.RunID}
		}
		cur.OnEvent = mode
		// Whom a member's event starts runs as is this run's identity now
		// (P4b): a run with none recorded leaves none, so no run starts.
		cur.Starter = ownerStarter(o.Starter, e.TenantID, e.UserID)
		return &cur, nil
	}, "run "+o.RunID, o.UserID)
}

// maxSpawnDepth bounds the walk to a spawn tree's root.
const maxSpawnDepth = 64

// rootStart is when the root of runID's spawn tree started; ok is false
// when the run is not in the store (a page restored with no run, a run
// purged since).
func (m *Manager) rootStart(ctx context.Context, runID string) (time.Time, bool, error) {
	var nf *store.ErrNotFound
	for range maxSpawnDepth {
		run, err := m.store.GetRun(ctx, runID)
		if errors.As(err, &nf) {
			return time.Time{}, false, nil
		}
		if err != nil {
			return time.Time{}, false, err
		}
		if run.ParentRunID == "" || run.ParentRunID == runID {
			return run.StartedAt, true, nil
		}
		runID = run.ParentRunID
	}
	return time.Time{}, false, fmt.Errorf("run %s: its spawn tree is deeper than %d", runID, maxSpawnDepth)
}

// surfaceOrigin is when surface e came to be (RFC IH §6.13.5): the earlier
// of when it was made persistent and when its row was made (a restored
// surface's row is newer than its persistence).
func surfaceOrigin(e store.WorkspaceExposure) time.Time {
	origin := e.CreatedAt
	if rec, ok := store.ParsePersist(e.Persist); ok && !rec.PersistedAt.IsZero() && rec.PersistedAt.Before(origin) {
		origin = rec.PersistedAt
	}
	return origin
}

// writePersist writes what next makes of e's record by compare-and-set,
// re-reading the row after a loss, and audits a record made or taken back.
// A row that closed, parked (for a taken-back record) or moved elsewhere
// meanwhile is ErrExposureNotFound.
func (m *Manager) writePersist(ctx context.Context, e store.WorkspaceExposure, next func(store.WorkspaceSurfacePersist, bool) (*store.WorkspaceSurfacePersist, error), by, subject string) (store.WorkspaceExposure, error) {
	for range 4 {
		cur, had := store.ParsePersist(e.Persist)
		want, err := next(cur, had)
		if err != nil {
			return store.WorkspaceExposure{}, err
		}
		var to *string
		if want != nil {
			b, err := json.Marshal(want)
			if err != nil {
				return store.WorkspaceExposure{}, err
			}
			text := string(b)
			to = &text
		}
		ok, err := m.store.WorkspaceExposureSetPersist(ctx, e.TenantID, e.ID, e.Persist, to, m.persist.MaxPerUser)
		var lim *store.ErrPersistLimit
		if errors.As(err, &lim) {
			return store.WorkspaceExposure{}, ErrPersistLimit
		}
		if err != nil {
			return store.WorkspaceExposure{}, err
		}
		if ok {
			switch {
			case !had && want != nil:
				m.recordPersist(e, "surface_persisted", by, subject, want.OnEvent)
			case had && want == nil:
				m.recordPersist(e, "surface_unpersisted", by, subject, "")
			}
			e.Persist = to
			return e, nil
		}
		again, err := m.store.WorkspaceExposureGet(ctx, e.TenantID, e.ID)
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return store.WorkspaceExposure{}, ErrExposureNotFound
		}
		if err != nil {
			return store.WorkspaceExposure{}, err
		}
		if !again.Live() || again.WorkspaceID != e.WorkspaceID || again.Parked() != e.Parked() {
			return store.WorkspaceExposure{}, ErrExposureNotFound
		}
		e = again
	}
	return store.WorkspaceExposure{}, fmt.Errorf("%w: the surface's record kept changing; try again", ErrNotReady)
}

// UpdatePersistAs is the owner's PATCH of persistent surface id (§6.13.5,
// §6.13.7): on_event changed, or with off the record taken back. A parked
// surface whose record is taken back has no run to close with, so it
// closes now (released). Only the surface's own user, by their own
// credential: every other caller, and a page that is not persistent, is
// ErrExposureNotFound or ErrNotPersistent.
//
// starter is the owner's own identity as their credential carries it: a
// change to on_event start records it as whom the started runs run as.
func (m *Manager) UpdatePersistAs(ctx context.Context, tenantID, userID, id string, onEvent *string, off bool, starter *store.WorkspaceSurfaceStarter) (store.WorkspaceExposure, error) {
	e, err := m.OwnedSurface(ctx, tenantID, userID, id)
	if err != nil {
		return store.WorkspaceExposure{}, err
	}
	if !e.IsPersistent() {
		return store.WorkspaceExposure{}, ErrNotPersistent
	}
	if off && e.Parked() {
		if _, err := m.closeSurfaceNow(ctx, e, SurfaceReleased); err != nil {
			return store.WorkspaceExposure{}, err
		}
		m.recordPersist(e, "surface_unpersisted", "person "+userID, userID, "")
		return m.store.WorkspaceExposureGet(ctx, tenantID, id)
	}
	mode := ""
	if onEvent != nil {
		if mode, err = persistOnEvent(*onEvent); err != nil {
			return store.WorkspaceExposure{}, err
		}
	}
	return m.writePersist(ctx, e, func(cur store.WorkspaceSurfacePersist, had bool) (*store.WorkspaceSurfacePersist, error) {
		if off || !had {
			return nil, nil
		}
		if mode != "" {
			cur.OnEvent = mode
		}
		if mode == store.SurfaceOnEventStart {
			cur.Starter = ownerStarter(starter, tenantID, userID)
		}
		return &cur, nil
	}, "person "+userID, userID)
}

// CloseExposureAs closes page id for its own user, or for an operator of
// its tenant (operator), for reason closed (RFC IH §6.13.5, D28): a live
// page, or a parked persistent surface. Every other caller is
// ErrExposureNotFound, as for an unknown id. The tenant is the caller's.
func (m *Manager) CloseExposureAs(ctx context.Context, tenantID, userID, id string, operator bool) error {
	e, r, err := m.liveExposure(ctx, tenantID, userID, id)
	if err == nil && e.IsMember() {
		err = ErrExposureNotFound
	}
	// The audit names who closed it: the owner, or a tenant operator
	// closing another user's page.
	by := "person " + userID
	if errors.Is(err, ErrExposureNotFound) && operator {
		by = "operator " + userID
		e, err = m.tenantLiveExposure(ctx, tenantID, id)
		if err == nil {
			r, err = m.store.WorkspaceGet(ctx, tenantID, e.WorkspaceID)
		}
	}
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return ErrExposureNotFound
		}
		return err
	}
	ok, err := m.closeExposureBy(ctx, tenantID, e, SurfaceClosedReason, m.now(), by, userID)
	if err != nil {
		return err
	}
	if ok {
		m.tellClosed(ctx, r, e, SurfaceClosedReason)
	}
	return nil
}

// CloseOwnSurface closes the run's own live surface id on its workspace
// name for good (reason closed, RFC IH §6.13.5): Surface op=close of a
// persistent surface, which then does not park. A parked surface is no
// run's: ErrSurfaceParked.
func (m *Manager) CloseOwnSurface(ctx context.Context, o Owner, name, id string) error {
	r, err := m.Get(ctx, o, name)
	if err != nil {
		return err
	}
	e, err := m.store.WorkspaceExposureGet(ctx, r.TenantID, id)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return ErrExposureNotFound
	}
	if err != nil {
		return err
	}
	if !e.Live() || e.WorkspaceID != r.ID || e.TenantID != r.TenantID {
		return ErrExposureNotFound
	}
	if e.Parked() {
		return ErrSurfaceParked
	}
	ok, err := m.closeExposure(ctx, r.TenantID, e, SurfaceClosedReason, m.now())
	if err != nil {
		return err
	}
	if ok {
		m.tellClosed(ctx, r, e, SurfaceClosedReason)
	}
	return nil
}

// tenantLiveExposure is the tenant's live exposure id, any user's: a tenant
// operator's close.
func (m *Manager) tenantLiveExposure(ctx context.Context, tenantID, id string) (store.WorkspaceExposure, error) {
	if !m.expose.Enabled || !validExposureID(id) {
		return store.WorkspaceExposure{}, ErrExposureNotFound
	}
	e, err := m.store.WorkspaceExposureGet(ctx, tenantID, id)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return store.WorkspaceExposure{}, ErrExposureNotFound
	}
	if err != nil {
		return store.WorkspaceExposure{}, err
	}
	if !e.Live() || e.TenantID != tenantID {
		return store.WorkspaceExposure{}, ErrExposureNotFound
	}
	return e, nil
}

// The reasons a persistent surface closes, beside the page reasons.
const (
	SurfaceClosedReason = store.WorkspaceExposureClosedClosed
	SurfaceDiscarded    = store.WorkspaceExposureClosedDiscarded
	SurfaceErased       = store.WorkspaceExposureClosedErased
	SurfaceOwnerGone    = store.WorkspaceExposureClosedOwnerGone
	SurfaceExpired      = store.WorkspaceExposureClosedExpired
	SurfacePersistOff   = store.WorkspaceExposureClosedPersistOff
)

// closeSurfaceNow closes surface e for reason, parked or not, and tells its
// run when one holds it.
func (m *Manager) closeSurfaceNow(ctx context.Context, e store.WorkspaceExposure, reason string) (bool, error) {
	ok, err := m.closeExposure(ctx, e.TenantID, e, reason, m.now())
	if err != nil || !ok || e.Parked() {
		return ok, err
	}
	if r, err := m.store.WorkspaceGet(ctx, e.TenantID, e.WorkspaceID); err == nil {
		m.tellClosed(ctx, r, e, reason)
	}
	return ok, nil
}

// dropParkedChannels drops the channels a parked surface kept, once it
// closed: its workspace declares none of them while parked, so the close's
// usual drop (dropSurfaceChannels) found nothing to take out.
func (m *Manager) dropParkedChannels(ctx context.Context, e store.WorkspaceExposure) {
	if _, err := m.store.ChannelDropWorkspaceChannels(ctx, e.TenantID, wsspec.WorkspaceChannelPrefix(e.WorkspaceID), surfaceKeptChannels(e.ID), false); err != nil {
		m.log.Warn("cannot drop a closed parked surface's channels; they go with its workspace", "exposure_id", e.ID, "err", err)
	}
}

// parkSurfaces parks, at the end of r's pin, each live persistent surface
// r's run holds, and returns every persistent surface of r that stays
// parked (those parked before included): the pages the release keeps. With
// workspace.surface.persist off it parks none and keeps none: they close
// with the release (persist_off).
func (m *Manager) parkSurfaces(ctx context.Context, r store.WorkspaceRow) map[string]bool {
	if r.Lifetime != store.WorkspaceLifetimeDurable || !m.persist.Enabled {
		return nil
	}
	list, err := m.store.WorkspaceExposureListByWorkspace(ctx, r.TenantID, r.ID)
	if err != nil {
		m.log.Warn("cannot list a released workspace's pages to park its surface; they close", "workspace_id", r.ID, "err", err)
		return nil
	}
	kept := map[string]bool{}
	for _, e := range list {
		switch {
		case !e.IsPersistent() || e.FluidTree == nil:
		case e.Parked():
			kept[e.ID] = true
		case e.RunID == r.OwnerRunID && m.parkSurface(ctx, r, e):
			kept[e.ID] = true
		}
	}
	return kept
}

// parkSurface parks persistent surface e at the end of r's pin: the
// cursors its run had read its channels to recorded, the pictures and
// scripts its tree names copied, its feeds marked stale, then the row
// parked by compare-and-set. Reports whether e is parked after it. The
// copies and marks are best effort: a picture the copy could not take
// draws missing (D24), a mark that could not be written leaves the feed's
// last status.
func (m *Manager) parkSurface(ctx context.Context, r store.WorkspaceRow, e store.WorkspaceExposure) bool {
	rec, ok := store.ParsePersist(e.Persist)
	if !ok {
		m.log.Warn("a persistent surface's record is unreadable; it closes with its run", "exposure_id", e.ID)
		return false
	}
	now := m.now().UTC()
	// The owner must still have the account the page was opened under: a
	// park that cannot tell, or finds it gone, closes the surface instead
	// of keeping it (§6.13.5).
	gone, err := m.ownerGone(ctx, e)
	if err != nil {
		m.log.Warn("cannot read a parking surface's owner; it closes with its run", "exposure_id", e.ID, "err", err)
		return false
	}
	if !gone {
		// The run that held it must not have outlived its user either.
		if aerr := m.ownerAlive(ctx, Owner{TenantID: r.TenantID, UserID: r.UserID, RunID: r.OwnerRunID, RootRunID: r.RootRunID}); aerr != nil {
			if !errors.Is(aerr, ErrOwnerGone) {
				m.log.Warn("cannot read whether a parking surface's run outlived its user; it closes with its run", "exposure_id", e.ID, "err", aerr)
				return false
			}
			gone = true
		}
	}
	if gone {
		if _, err := m.closeExposure(ctx, e.TenantID, e, SurfaceOwnerGone, now); err != nil {
			m.log.Warn("cannot close a surface whose owner is gone", "exposure_id", e.ID, "err", err)
		}
		return false
	}
	rec.Cursors = m.runCursors(ctx, r)
	// The run that held it ends here: no start is in flight past it.
	rec.Starting = nil
	b, err := json.Marshal(rec)
	if err != nil {
		return false
	}
	m.copySurfaceAssets(ctx, r, e)
	m.markFeedsStale(ctx, e, now)
	ok, err = m.store.WorkspaceExposurePark(ctx, r.TenantID, e.ID, r.OwnerRunID, string(b), now)
	if err != nil {
		m.log.Warn("cannot park a persistent surface; it closes with its run", "exposure_id", e.ID, "err", err)
		return false
	}
	if !ok {
		cur, err := m.store.WorkspaceExposureGet(ctx, r.TenantID, e.ID)
		return err == nil && cur.Live() && cur.Parked()
	}
	m.recordPersist(e, "surface_parked", "run "+r.OwnerRunID, r.UserID, rec.OnEvent)
	// Agent members the owning agent added end with its run (D29).
	m.dropRunMembers(ctx, e, "", "park")
	if m.surfaceClosed != nil {
		m.surfaceClosed(ctx, r.OwnerRunID, SurfaceClosed{ExposureID: e.ID, Reason: SurfaceParkedNotice})
	}
	return true
}

// runCursors reads where r's run had read the surface's listened channels
// to: an adopting run goes on from there (§6.13.3).
func (m *Manager) runCursors(ctx context.Context, r store.WorkspaceRow) map[string]string {
	out := map[string]string{}
	for _, name := range surfaceListened {
		c, err := m.store.ChannelCommittedCursorAs(ctx, surfaceCursorKey(r, name, r.OwnerRunID))
		if err != nil {
			m.log.Warn("cannot read where a run read its surface's channel; an adopting run reads it from its oldest message", "workspace_id", r.ID, "channel", name, "err", err)
			continue
		}
		if c != "" {
			out[name] = c
		}
	}
	return out
}

// surfaceCursorKey is runID's own cursor on channel name of r, as the run's
// listener reads it.
func surfaceCursorKey(r store.WorkspaceRow, name, runID string) store.ChannelCursorKey {
	return store.ChannelCursorKey{TenantID: r.TenantID, Channel: wsspec.StoredName(r.ID, name), Scope: store.MemoryScopeTenant,
		Subscriber: store.ChannelRunSubscriber(runID)}
}

// copySurfaceAssets copies the pictures, component scripts and clips e's
// tree names from r into the core (D24): only those, each within its own
// bound, all within persist.max_asset_mb. Sounds and clips come last, so a large one
// takes no picture's room. One the copy cannot take is left out.
func (m *Manager) copySurfaceAssets(ctx context.Context, r store.WorkspaceRow, e store.WorkspaceExposure) {
	tree, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		return
	}
	type want struct {
		path, media string
		max         int64
	}
	var files []want
	for _, p := range fluid.PictureFiles(tree) {
		if fluid.PicturePath(p) {
			files = append(files, want{p, fluid.PictureTypes[strings.ToLower(path.Ext(p))], fluid.MaxPicture})
		}
	}
	for _, name := range fluid.ComponentNames(tree) {
		files = append(files, want{"components/" + name + ".js", "text/javascript; charset=utf-8", maxComponentAsset})
	}
	for _, p := range fluid.LottieFiles(tree) {
		if fluid.LottieFile(p) {
			files = append(files, want{p, media.TypeLottie, media.MaxLottieBytes})
		}
	}
	clips := fluid.SoundFiles(tree)
	for _, p := range fluid.ClipFiles(tree) {
		if !slices.Contains(clips, p) { // a file may be both
			clips = append(clips, p)
		}
	}
	for _, p := range clips {
		if mt := fluid.ClipFileType(p); mt != "" {
			files = append(files, want{p, mt, m.persist.MaxAssetBytes})
		}
	}
	if len(files) == 0 {
		return
	}
	left := m.persist.MaxAssetBytes
	var assets []store.WorkspaceExposureAsset
	for _, f := range files {
		if left <= 0 {
			break
		}
		if fluid.ClipFileType(f.path) != "" {
			// Asked first: a large clip would be read up to the bound only
			// to be dropped.
			if fi, err := m.StatRow(ctx, r, workspace.FStatArgs{Path: f.path}); err != nil || fi.Size > left {
				m.log.Info("a parked surface's clip was not copied; it draws missing", "exposure_id", e.ID, "path", f.path, "err", err)
				continue
			}
		}
		var buf bytes.Buffer
		if _, err := m.GetFileRow(ctx, r, workspace.GetArgs{Path: f.path}, &buf, min(f.max, left)); err != nil {
			m.log.Info("a parked surface's file was not copied; it draws missing", "exposure_id", e.ID, "path", f.path, "err", err)
			continue
		}
		sum := sha256.Sum256(buf.Bytes())
		assets = append(assets, store.WorkspaceExposureAsset{Path: f.path, SHA256: hex.EncodeToString(sum[:]), MediaType: f.media, Bytes: buf.Bytes()})
		left -= int64(buf.Len())
	}
	if err := m.store.WorkspaceExposureAssetsPut(ctx, r.TenantID, e.ID, assets); err != nil {
		m.log.Warn("cannot keep a parked surface's pictures and scripts; they draw missing", "exposure_id", e.ID, "err", err)
	}
}

// markFeedsStale writes stale_since on each of e's feeds' status (D30): the
// page then shows the values as stale whatever their age.
func (m *Manager) markFeedsStale(ctx context.Context, e store.WorkspaceExposure, at time.Time) {
	if e.FluidFeeds == nil {
		return
	}
	feeds, err := fluid.ParseStoredFeeds([]byte(*e.FluidFeeds))
	if err != nil || len(feeds.Feeds) == 0 {
		return
	}
	var raw []byte
	if e.FluidData != nil {
		raw = []byte(*e.FluidData)
	}
	cur, err := fluid.ParseData(raw)
	if err != nil {
		return
	}
	// The core's own write: the bound is the largest a model may hold, so
	// a few more bytes of status never refuse it.
	next, changed, err := fluid.MarkFeedsStale(cur, feeds, at, fluid.DataOptions{MaxBytes: fluid.MaxMaxDataBytes})
	if err != nil || !changed {
		return
	}
	b, err := json.Marshal(next)
	if err != nil {
		return
	}
	text := string(b)
	if _, err := m.store.WorkspaceExposureSetData(ctx, e.TenantID, e.ID, e.FluidData, &text); err != nil {
		m.log.Warn("cannot mark a parking surface's feeds stale", "exposure_id", e.ID, "err", err)
	}
}

// SurfaceAsset is the copy parked surface e keeps of file rel (D24): what
// its page reads instead of the workspace. The caller has admitted the
// request to e and checked rel is a file the tree names.
func (m *Manager) SurfaceAsset(ctx context.Context, e store.WorkspaceExposure, rel string) (store.WorkspaceExposureAsset, error) {
	if !e.Parked() {
		return store.WorkspaceExposureAsset{}, ErrNotFound
	}
	a, err := m.store.WorkspaceExposureAssetGet(ctx, e.TenantID, e.ID, rel)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return store.WorkspaceExposureAsset{}, ErrNotFound
	}
	return a, err
}

// ParkedSurface is a workspace's parked persistent surface, as the
// Workspace tool tells a new run of it (§6.13.8).
type ParkedSurface struct {
	Exposure store.WorkspaceExposure
	Record   store.WorkspaceSurfacePersist
	// Members is how many member entries it has; QueuedEvents how many
	// events wait for a run to adopt it.
	Members, QueuedEvents int
}

// ParkedSurfaceOf is the parked persistent surface workspace r shows, if
// any. It grants nothing: the adoption asks everything again.
func (m *Manager) ParkedSurfaceOf(ctx context.Context, r store.WorkspaceRow) (ParkedSurface, bool, error) {
	if r.Lifetime != store.WorkspaceLifetimeDurable || !m.expose.Enabled {
		return ParkedSurface{}, false, nil
	}
	list, err := m.store.WorkspaceExposureListByWorkspace(ctx, r.TenantID, r.ID)
	if err != nil {
		return ParkedSurface{}, false, err
	}
	for _, e := range list {
		if !e.Parked() || e.TenantID != r.TenantID || e.UserID != r.UserID || e.FluidTree == nil {
			continue
		}
		rec, _ := store.ParsePersist(e.Persist)
		ps := ParkedSurface{Exposure: e, Record: rec}
		if ms, err := m.store.WorkspaceExposureMemberList(ctx, e.TenantID, e.ID); err == nil {
			ps.Members = len(ms)
		}
		if n, err := m.QueuedEvents(ctx, e); err == nil {
			ps.QueuedEvents = n
		}
		return ps, true, nil
	}
	return ParkedSurface{}, false, nil
}

// QueuedEvents is how many events wait on parked surface e's events
// channel past where its last run read, up to SurfaceQueueMax.
func (m *Manager) QueuedEvents(ctx context.Context, e store.WorkspaceExposure) (int, error) {
	rec, _ := store.ParsePersist(e.Persist)
	msgs, err := m.store.ChannelPeek(ctx, e.TenantID, wsspec.StoredName(e.WorkspaceID, fluid.ChannelEvents), store.MemoryScopeTenant, "",
		rec.Cursors[fluid.ChannelEvents], SurfaceQueueMax)
	if err != nil {
		return 0, err
	}
	return len(msgs), nil
}

// AdoptSurface gives the parked persistent surface of workspace r to run o
// (RFC IH §6.13.3, D25): r is the durable workspace o's run holds now (its
// open passed every takeover check of RFC GW P12 and RFC ID part D), agent
// is o's agent's name, which must be the one that kept it. The caller has
// checked the run's grants as its definition holds them now. o's cursors on
// the surface's channels start where the last run read them, so o receives
// what was queued while parked, once. Returns the adopted row.
//
// The adoption clears the surface's feeds in its own write and hands their
// definitions back (Adopted.Feeds): the caller stores back only those the
// adopting run may run (D30), so a recheck that fails, or a write after it
// that fails, leaves none running.
func (m *Manager) AdoptSurface(ctx context.Context, o Owner, r store.WorkspaceRow, agent string) (Adopted, error) {
	if !m.persist.Enabled {
		return Adopted{}, ErrPersistOff
	}
	// A run that outlived its user adopts nothing, before any cursor or
	// row is touched (§6.13.5).
	if err := m.ownerAlive(ctx, o); err != nil {
		return Adopted{}, err
	}
	if o.IsPrincipal() {
		return Adopted{}, ErrDurableOverMCP
	}
	if r.TenantID != o.TenantID || r.UserID != o.UserID || o.UserID == "" || r.OwnerKind != store.WorkspaceOwnerRun || r.OwnerRunID != o.RunID ||
		r.Lifetime != store.WorkspaceLifetimeDurable || r.State != store.WorkspaceReady {
		return Adopted{}, ErrNoParkedSurface
	}
	ps, ok, err := m.ParkedSurfaceOf(ctx, r)
	if err != nil {
		return Adopted{}, err
	}
	if !ok {
		return Adopted{}, ErrNoParkedSurface
	}
	e := ps.Exposure
	if e.TenantID != o.TenantID || e.UserID != o.UserID {
		return Adopted{}, ErrNoParkedSurface
	}
	if ps.Record.Agent == "" || ps.Record.Agent != agent {
		return Adopted{}, ErrAdoptAgent
	}
	if gone, err := m.ownerGone(ctx, e); err != nil {
		return Adopted{}, err
	} else if gone {
		if _, err := m.closeSurfaceNow(ctx, e, SurfaceOwnerGone); err != nil {
			m.log.Warn("cannot close a surface whose owner is gone", "exposure_id", e.ID, "err", err)
		}
		return Adopted{}, ErrNoParkedSurface
	}
	for _, name := range surfaceListened {
		c := ps.Record.Cursors[name]
		if c == "" {
			continue
		}
		if err := m.store.ChannelAckAs(ctx, surfaceCursorKey(r, name, o.RunID), c); err != nil && !errors.Is(err, store.ErrChannelCursorRegression) {
			return Adopted{}, err
		}
	}
	won, err := m.store.WorkspaceExposureAdopt(ctx, e.TenantID, e.ID, o.RunID, e.FluidFeeds, m.now().UTC())
	if err != nil {
		return Adopted{}, err
	}
	if !won {
		return Adopted{}, fmt.Errorf("%w: another run adopted it, or it closed, meanwhile", ErrNoParkedSurface)
	}
	m.recordPersist(e, "surface_adopted", "run "+o.RunID, o.UserID, ps.Record.OnEvent)
	adopted, err := m.store.WorkspaceExposureGet(ctx, e.TenantID, e.ID)
	if err != nil {
		return Adopted{}, err
	}
	if next, err := m.recordAdopter(ctx, adopted, o); err != nil {
		// The surface is this run's: only whom a later start runs as is
		// left as the run before had it, that same user and agent's.
		m.log.Warn("cannot record whom a member's event starts runs as on an adopted surface", "exposure_id", e.ID, "err", err)
	} else {
		adopted = next
	}
	// The run entries the run before added end with it (owner ruling
	// 2026-12-16): the park removed them; this catches a park that could not.
	m.dropRunMembers(ctx, adopted, o.RunID, "adopt")
	return Adopted{Exposure: adopted, Feeds: e.FluidFeeds}, nil
}

// Adopted is an adoption's outcome: the row, adopted and with no feeds,
// and the feed definitions it had while parked.
type Adopted struct {
	Exposure store.WorkspaceExposure
	Feeds    *string
}

// CloseUserSurfaces closes every live page of subject in tenantID,
// persistent or not, owner_gone (§6.13.5): the user delete calls it before
// the row goes, so no page outlives the account it belongs to, and again
// once the row and its deletion mark are written.
func (m *Manager) CloseUserSurfaces(ctx context.Context, tenantID, subject string) error {
	return m.CloseUserSurfacesWith(ctx, tenantID, subject, SurfaceOwnerGone)
}

// CloseErasedUserSurfaces closes every live page of subject in tenantID
// with reason erased (D28): the erasure's account step calls it once the
// tombstone and its deletion mark are written, before the durable
// workspaces go, so the pages carry the erasure's reason, not owner_gone.
func (m *Manager) CloseErasedUserSurfaces(ctx context.Context, tenantID, subject string) error {
	return m.CloseUserSurfacesWith(ctx, tenantID, subject, SurfaceErased)
}

// CloseUserSurfacesWith closes every live page of subject in tenantID for
// reason. Each call drops the cached deletion mark lookups, so no admission
// here serves a page on a lookup from before the mark.
func (m *Manager) CloseUserSurfacesWith(ctx context.Context, tenantID, subject, reason string) error {
	if subject == "" {
		return nil
	}
	m.forgetMarks()
	// And their cached standing as a member of others' surfaces, so a page
	// of theirs there is refused at its next recheck, not up to
	// memberRecheck later.
	m.forgetMemberFacts(tenantID, subject)
	list, err := m.store.WorkspaceExposureListByUser(ctx, tenantID, subject)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range list {
		if e.TenantID != tenantID || e.UserID != subject {
			continue
		}
		if _, err := m.closeSurfaceNow(ctx, e, reason); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ownerGone reports whether surface e's owner can no longer sign in under
// the account the page was opened with (§6.13.5): their row there and
// disabled, or an erasure's tombstone; or a deletion mark of the subject
// at or after the page's origin (surfaceOrigin; whatever user row exists
// now, so a user made again under the subject never revives an old page),
// or with a mark, no row there now, or a mark at or after the start of the
// root of the page's run (a page a run that outlived its user left
// behind). A row there now was made after the last mark, whatever
// CreatedAt it carries (the delete removes the row in the mark's own
// transaction; a snapshot restore keeps the old CreatedAt). A missing row
// with no mark is not gone: a deployment that keeps no user rows has
// owners all the same. A fault is returned, never read as either.
func (m *Manager) ownerGone(ctx context.Context, e store.WorkspaceExposure) (bool, error) {
	return m.ownerGoneWith(ctx, e, m.store.UserLastDeletedAt)
}

// markReader reads a subject's last deletion mark.
type markReader func(ctx context.Context, tenantID, subject string) (time.Time, bool, error)

// ownerGoneWith is ownerGone with the deletion mark read through marks: the
// user row (status, tombstone) is always read fresh.
func (m *Manager) ownerGoneWith(ctx context.Context, e store.WorkspaceExposure, marks markReader) (bool, error) {
	row, err := m.store.UserGet(ctx, e.TenantID, e.UserID)
	var nf *store.ErrNotFound
	noRow := errors.As(err, &nf)
	if err != nil && !noRow {
		return false, err
	}
	if !noRow && row.TenantID == e.TenantID {
		// D28 names a disabled owner: a pending one (awaiting approval)
		// keeps their pages. An erasure's tombstone is gone, mark or none.
		if row.Status == "disabled" || !row.ErasedAt.IsZero() {
			return true, nil
		}
	}
	at, marked, err := marks(ctx, e.TenantID, e.UserID)
	if err != nil || !marked {
		return false, err
	}
	if !at.Before(surfaceOrigin(e)) || noRow || row.TenantID != e.TenantID {
		return true, nil
	}
	if e.RunID == "" {
		return false, nil
	}
	start, ok, err := m.rootStart(ctx, e.RunID)
	if err != nil || !ok {
		return false, err
	}
	return !at.Before(start), nil
}

// sweepParked closes the parked surfaces the operator's switch or their
// owner's account no longer allows (§6.13.5): every one when persistence
// is off (persist_off), else those whose owner is gone (owner_gone). The
// idle sweep closes the idle ones (expired).
func (m *Manager) sweepParked(ctx context.Context) {
	if !m.persist.Enabled {
		parked, err := m.store.WorkspaceExposureListParked(ctx)
		if err != nil {
			m.log.Warn("cannot list parked surfaces", "err", err)
		}
		for _, e := range parked {
			if _, err := m.closeSurfaceNow(ctx, e, SurfacePersistOff); err != nil {
				m.log.Warn("cannot close a parked surface", "exposure_id", e.ID, "reason", SurfacePersistOff, "err", err)
			}
		}
	}
	// Every live page whose owner is gone, run-held or parked. The listing
	// leaves out each page's tree, data, feeds and design, which the owner
	// check never reads; a page found gone is read whole to close it (its
	// tree decides which channels go).
	live, err := m.store.WorkspaceExposureListLiveBrief(ctx)
	if err != nil {
		m.log.Warn("cannot list live pages for their owners", "err", err)
		return
	}
	for _, brief := range live {
		gone, err := m.ownerGone(ctx, brief)
		if err != nil {
			m.log.Warn("cannot read a page's owner", "exposure_id", brief.ID, "err", err)
			continue
		}
		if !gone {
			continue
		}
		e, err := m.store.WorkspaceExposureGet(ctx, brief.TenantID, brief.ID)
		if err != nil {
			var nf *store.ErrNotFound
			if !errors.As(err, &nf) {
				m.log.Warn("cannot read a page whose owner is gone", "exposure_id", brief.ID, "err", err)
			}
			continue
		}
		if !e.Live() {
			continue
		}
		if _, err := m.closeSurfaceNow(ctx, e, SurfaceOwnerGone); err != nil {
			m.log.Warn("cannot close a page whose owner is gone", "exposure_id", e.ID, "err", err)
		}
	}
}

// guardParkedChannels refuses a declaration of r that names a surface
// channel while r keeps a parked surface: only its adopter declares those
// again, so no other run of the user reads what members posted for the
// surface's own agent. It reads the parked pages as the drops keeping their
// channels do (parkedSurfaceIDs), never through a switch: with expose off
// the queued events are still there to read.
func (m *Manager) guardParkedChannels(ctx context.Context, r store.WorkspaceRow, decl store.WorkspaceChannels) error {
	if r.Lifetime != store.WorkspaceLifetimeDurable {
		return nil
	}
	names := false
	for _, n := range fluid.Channels {
		if _, ok := decl[n]; ok {
			names = true
		}
	}
	if !names {
		return nil
	}
	if parked, err := m.parkedSurfaceIDs(ctx, r); err != nil {
		return err
	} else if len(parked) > 0 {
		return ErrSurfaceChannelsParked
	}
	return nil
}

// recordPersist writes the audit event of a persistent surface's change.
func (m *Manager) recordPersist(e store.WorkspaceExposure, action, by, subject, detail string) {
	if m.audit == nil {
		return
	}
	_ = m.audit.Record(audit.Event{
		Action: action, ActorTenant: e.TenantID, ActorSubject: subject,
		TargetTenant: e.TenantID, TargetName: "exposure:" + e.ID, TargetSubject: "user:" + e.UserID,
		WorkspaceID: e.WorkspaceID, WorkspaceOwnerRunID: e.RunID, WorkspaceAccess: detail, WorkspaceOp: by,
	}) // best effort: an audit sink that fails does not refuse the change
}
