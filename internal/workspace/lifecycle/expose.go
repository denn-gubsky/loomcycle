package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ExposeLimits are workspace.expose, resolved (RFC GW §5.3, P9 plan §3.3).
type ExposeLimits struct {
	// Enabled lets a run publish a port. Turning it off closes every
	// exposure at its next request: OpenExposure refuses them all.
	Enabled bool
	// MaxPerWorkspace bounds one workspace's exposures; zero is 2.
	MaxPerWorkspace int
	// IdleTimeout closes an exposure no request used for this long; zero is
	// 15 minutes.
	IdleTimeout time.Duration
	// MaxIdleTimeout bounds the idle timeout an agent may ask for one page
	// (RFC HI §3); zero is IdleTimeout, so an agent can ask for no more
	// than the operator's own.
	MaxIdleTimeout time.Duration
	// MaxLease bounds one lease a client takes on a page (RFC HI §2,
	// workspace.expose.max_lease_s, resolved by the config). Unlike the
	// bounds above, zero is not a default: it turns leases off.
	MaxLease time.Duration
}

// The bounds of an exposure's own fields.
const (
	maxExposureTitle = 200
	// exposureTouchEvery spaces the writes of an exposure's last use: a page
	// of 30 assets is one write, not thirty.
	exposureTouchEvery = 30 * time.Second
	// exposeRecheckTimeout bounds the owner's re-check after a page's
	// insert, and its close, which run past the request.
	exposeRecheckTimeout = 30 * time.Second
	// minPageIdleTimeout is the shortest idle timeout an agent may ask for:
	// twice the touch spacing, so a page in use never reads as idle.
	minPageIdleTimeout = 2 * exposureTouchEvery
	// closedExposureKeep is how long a closed page's row is kept for a
	// client to ask why it went (RFC HI D6).
	closedExposureKeep = 24 * time.Hour
)

// MinPageIdleTimeoutS is minPageIdleTimeout in seconds: the low end of the
// idle_timeout_s range a page may carry, a restored one's included.
const MinPageIdleTimeoutS = int(minPageIdleTimeout / time.Second)

var (
	// ErrExposeOff is an expose while workspace.expose is off.
	ErrExposeOff = errors.New("this runtime serves no workspace pages (workspace.expose is off)")
	// ErrExposureNotFound is every reason the route answers "no such
	// exposure": unknown, another user's or tenant's, closed, idle, or its
	// workspace not ready. One error, so none of them can be told apart.
	ErrExposureNotFound = errors.New("no such exposure")
	// ErrExposureLimit is a workspace exposing the most ports it may.
	ErrExposureLimit = errors.New("the workspace exposes the most ports it may; unexpose one first")
	// ErrPortExposed is a port the workspace exposes already.
	ErrPortExposed = errors.New("the workspace exposes this port already")
	// ErrExposeArgument is an expose whose port, title or kind is refused.
	ErrExposeArgument = errors.New("invalid expose argument")
)

// SetExpose sets workspace.expose. Boot wiring only.
func (m *Manager) SetExpose(l ExposeLimits) {
	if l.MaxPerWorkspace <= 0 {
		l.MaxPerWorkspace = 2
	}
	if l.IdleTimeout <= 0 {
		l.IdleTimeout = 15 * time.Minute
	}
	if l.MaxIdleTimeout <= 0 {
		l.MaxIdleTimeout = l.IdleTimeout
	}
	m.expose = l
}

// ExposeEnabled reports whether workspace.expose is on.
func (m *Manager) ExposeEnabled() bool { return m.expose.Enabled }

// ExposurePrefix is the API route an exposure is served under, with its
// trailing slash: what expose returns as base_path.
func ExposurePrefix(id string) string { return "/v1/workspaces/exposures/" + id + "/" }

// Expose publishes port of the run's workspace name to the run's user. The
// caller has checked the grant. Only a run owns an exposure: a workspace
// opened over the MCP server has no user conversation to show a page in.
// idleTimeoutS is the page's own idle timeout (RFC HI §3); zero is the
// operator's.
func (m *Manager) Expose(ctx context.Context, o Owner, name string, port int, title, kind string, idleTimeoutS int) (store.WorkspaceExposure, error) {
	if !m.expose.Enabled {
		return store.WorkspaceExposure{}, ErrExposeOff
	}
	if o.IsPrincipal() || o.UserID == "" {
		// The route lets in the workspace's user only; a run with none
		// could never open it.
		return store.WorkspaceExposure{}, ErrNotFound
	}
	if port < 1 || port > 65535 {
		return store.WorkspaceExposure{}, fmt.Errorf("%w: port must be from 1 to 65535", ErrExposeArgument)
	}
	if kind == "" {
		kind = store.WorkspaceExposurePage
	}
	if kind != store.WorkspaceExposurePage && kind != store.WorkspaceExposurePanel {
		return store.WorkspaceExposure{}, fmt.Errorf("%w: kind %q: want page or panel", ErrExposeArgument, kind)
	}
	title = strings.TrimSpace(title)
	if len(title) > maxExposureTitle || !utf8.ValidString(title) || strings.ContainsAny(title, "\r\n\x00") {
		return store.WorkspaceExposure{}, fmt.Errorf("%w: title: at most %d bytes of one line of text", ErrExposeArgument, maxExposureTitle)
	}
	var idle *int
	if idleTimeoutS != 0 {
		lo, hi := int(minPageIdleTimeout/time.Second), int(m.expose.MaxIdleTimeout/time.Second)
		if idleTimeoutS < lo || idleTimeoutS > hi {
			return store.WorkspaceExposure{}, fmt.Errorf("%w: idle_timeout_s %d: the operator's bound is %d to %d seconds (workspace.expose.max_idle_timeout_s)",
				ErrExposeArgument, idleTimeoutS, lo, hi)
		}
		idle = &idleTimeoutS
	}
	r, err := m.Get(ctx, o, name)
	if err != nil {
		return store.WorkspaceExposure{}, err
	}
	if r.State != store.WorkspaceReady {
		return store.WorkspaceExposure{}, fmt.Errorf("%w: %q is %s", ErrNotReady, r.Name, r.State)
	}
	id, err := newExposureID()
	if err != nil {
		return store.WorkspaceExposure{}, err
	}
	// A run that outlived its user's deletion shows no page (RFC IH
	// §6.13.5). A fault reading it refuses the page.
	if err := m.ownerAlive(ctx, o); err != nil {
		return store.WorkspaceExposure{}, err
	}
	e, err := m.store.WorkspaceExposureCreate(ctx, store.WorkspaceExposure{ID: id, TenantID: r.TenantID, UserID: r.UserID,
		WorkspaceID: r.ID, Port: port, Title: title, Kind: kind, WorkspaceName: r.Name, RunID: r.OwnerRunID, IdleTimeoutS: idle},
		m.expose.MaxPerWorkspace)
	if err == nil {
		// A delete that landed between the check and the insert: the page
		// closes at once, as its owner is gone. The check and the close
		// run past a request that hung up meanwhile, so a fault closes the
		// page too rather than leave it live.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exposeRecheckTimeout)
		defer cancel()
		if oerr := m.ownerAlive(dctx, o); oerr != nil {
			if _, cerr := m.closeExposure(dctx, e.TenantID, e, SurfaceOwnerGone, m.now()); cerr != nil {
				m.log.Warn("cannot close a page whose owner was deleted as it opened", "exposure_id", e.ID, "err", cerr)
			}
			return store.WorkspaceExposure{}, oerr
		}
	}
	var lim *store.ErrExposureLimit
	var conflict *store.ErrConflict
	switch {
	case errors.As(err, &lim):
		return store.WorkspaceExposure{}, ErrExposureLimit
	case errors.As(err, &conflict):
		return store.WorkspaceExposure{}, ErrPortExposed
	}
	return e, err
}

// Unexpose closes the run's workspace's exposure of port, and reports
// whether there was one.
func (m *Manager) Unexpose(ctx context.Context, o Owner, name string, port int) (bool, error) {
	r, err := m.Get(ctx, o, name)
	if err != nil {
		return false, err
	}
	list, err := m.store.WorkspaceExposureListByWorkspace(ctx, r.TenantID, r.ID)
	if err != nil {
		return false, err
	}
	found := false
	for _, e := range list {
		// A parked surface is no run's to close: its owner closes it, or a
		// run of its agent adopts it first (RFC IH §6.13.5).
		if e.Port != port || e.Parked() {
			continue
		}
		ok, err := m.closeExposure(ctx, r.TenantID, e, SurfaceUnexposed, m.now())
		if err != nil {
			return false, err
		}
		if ok {
			m.tellClosed(ctx, r, e, SurfaceUnexposed)
		}
		found = found || ok
	}
	return found, nil
}

// Exposures lists the run's workspace's exposures.
func (m *Manager) Exposures(ctx context.Context, o Owner, name string) ([]store.WorkspaceExposure, error) {
	r, err := m.Get(ctx, o, name)
	if err != nil {
		return nil, err
	}
	return m.store.WorkspaceExposureListByWorkspace(ctx, r.TenantID, r.ID)
}

// OpenExposure is the route's whole decision (RFC GW D22, P9 plan D-P9-8):
// the exposure id, read in the caller's tenant, of a run-owned ready
// workspace whose user is the caller, while workspace.expose is on and the
// exposure has neither closed nor gone idle. Every other case is
// ErrExposureNotFound, the answer for an unknown id, so an id cannot be
// probed. There is no admin exemption: a page is model-written active
// content shown to one user. A store fault is returned as it is (the route
// fails closed on it). A member of a shared surface is refused here as any
// other caller is: only OpenExposureAs admits one.
func (m *Manager) OpenExposure(ctx context.Context, tenantID, userID, id string) (store.WorkspaceExposure, store.WorkspaceRow, error) {
	e, r, err := m.OpenExposureAs(ctx, tenantID, userID, id)
	if err == nil && e.IsMember() {
		return store.WorkspaceExposure{}, store.WorkspaceRow{}, ErrExposureNotFound
	}
	return e, r, err
}

// OpenExposureAs is OpenExposure that also admits a member of a shared
// surface (RFC IH §6.3), with their role in the returned row's MemberRole.
// Its caller takes on enforcing that role: a viewer may read the page and
// post nothing but their own host context. Only the paths that do call it,
// so a path that never learned of roles stays the owner's alone.
func (m *Manager) OpenExposureAs(ctx context.Context, tenantID, userID, id string) (store.WorkspaceExposure, store.WorkspaceRow, error) {
	e, r, err := m.liveExposure(ctx, tenantID, userID, id)
	if err != nil {
		return store.WorkspaceExposure{}, store.WorkspaceRow{}, err
	}
	if now := m.now().UTC(); now.Sub(e.LastUsedAt) > exposureTouchEvery {
		if err := m.store.WorkspaceExposureTouch(ctx, tenantID, id, now); err != nil {
			m.log.Warn("cannot record an exposure's use", "exposure_id", id, "err", err)
		}
	}
	return e, r, nil
}

// liveExposure is OpenExposure's decision without the use: the page as the
// route would serve it, closing it idle when past its deadline.
func (m *Manager) liveExposure(ctx context.Context, tenantID, userID, id string) (store.WorkspaceExposure, store.WorkspaceRow, error) {
	none := func() (store.WorkspaceExposure, store.WorkspaceRow, error) {
		return store.WorkspaceExposure{}, store.WorkspaceRow{}, ErrExposureNotFound
	}
	if !m.expose.Enabled || userID == "" || !validExposureID(id) {
		return none()
	}
	e, err := m.store.WorkspaceExposureGet(ctx, tenantID, id)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return none()
	}
	if err != nil {
		return store.WorkspaceExposure{}, store.WorkspaceRow{}, err
	}
	r, err := m.store.WorkspaceGet(ctx, tenantID, e.WorkspaceID)
	if errors.As(err, &nf) {
		return none()
	}
	if err != nil {
		return store.WorkspaceExposure{}, store.WorkspaceRow{}, err
	}
	// The queries ask for the tenant already; this keeps a store that ever
	// got it wrong from widening who may open a page.
	// A closed row is kept (RFC HI D6) and answers as a missing one.
	if !e.Live() || e.TenantID != tenantID || r.TenantID != tenantID || r.UserID != e.UserID {
		return none()
	}
	if e.Parked() {
		// A parked persistent surface (RFC IH §6.13.3) is served from the
		// core with no run and no session: its durable workspace may be
		// parked, held by another run of its user, or lost.
		ok, err := m.servesParked(ctx, e, r)
		if err != nil {
			return store.WorkspaceExposure{}, store.WorkspaceRow{}, err
		}
		if !ok {
			return none()
		}
	} else if r.OwnerKind != store.WorkspaceOwnerRun || r.State != store.WorkspaceReady {
		return none()
	}
	// Every live page, parked or not, closes once its owner is gone (RFC
	// IH §6.13.5): deleted after the page was made, or disabled. The row is
	// read every time; the deletion mark lookup at most every markRecheck
	// (owner_cache.go).
	if gone, err := m.ownerGoneCached(ctx, e); err != nil {
		return store.WorkspaceExposure{}, store.WorkspaceRow{}, err
	} else if gone {
		if _, err := m.closeSurfaceNow(ctx, e, SurfaceOwnerGone); err != nil {
			m.log.Warn("cannot close a page whose owner is gone", "exposure_id", e.ID, "err", err)
		}
		return none()
	}
	if e.UserID != userID {
		// Not the page's own user: a member of a shared surface (RFC IH
		// §6.3), or no one. Every other check above holds for a member as
		// for the owner.
		role, err := m.memberRole(ctx, e, userID)
		if err != nil {
			return store.WorkspaceExposure{}, store.WorkspaceRow{}, err
		}
		if role == "" {
			return none()
		}
		e.MemberRole = role
	}
	now := m.now().UTC()
	if now.After(m.ExposureDeadline(e)) {
		ok, err := m.closeExposure(ctx, tenantID, e, idleReason(e), now)
		if err != nil {
			m.log.Warn("cannot close an idle exposure", "exposure_id", id, "err", err)
		}
		if ok {
			m.tellClosed(ctx, r, e, idleReason(e))
		}
		return none()
	}
	return e, r, nil
}

// servesParked reports whether parked surface e of workspace r is served:
// persistence still on, and its workspace still its user's durable one
// (lost included: a parked page needs no worker, §6.13.5). Its owner is
// checked by liveExposure, as every page's is.
func (m *Manager) servesParked(_ context.Context, _ store.WorkspaceExposure, r store.WorkspaceRow) (bool, error) {
	if !m.persist.Enabled || r.Lifetime != store.WorkspaceLifetimeDurable ||
		(r.OwnerKind != store.WorkspaceOwnerRun && r.OwnerKind != store.WorkspaceOwnerParked) ||
		(r.State != store.WorkspaceReady && r.State != store.WorkspaceLost) {
		return false, nil
	}
	return true, nil
}

// idleReason is why page e closes past its idle deadline: a persistent
// surface expires (RFC IH §6.13.5), any other page goes idle.
func idleReason(e store.WorkspaceExposure) string {
	if e.IsPersistent() {
		return SurfaceExpired
	}
	return SurfaceIdle
}

// SweepExposures closes the exposures idle past their timeout, every
// tenant's, and returns how many; it then purges the rows closed more than a
// day ago (RFC HI D6) and collects the surface media no surface refers to
// (RFC IR §4.2).
func (m *Manager) SweepExposures(ctx context.Context) (int, error) {
	now := m.now()
	// A page's own timeout may be shorter than the operator's, down to
	// minPageIdleTimeout: list from the shorter, and decide by each row's.
	idle, err := m.store.WorkspaceExposureListIdle(ctx, now.Add(-min(m.expose.IdleTimeout, minPageIdleTimeout)))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range idle {
		if !now.After(m.ExposureDeadline(e)) {
			continue
		}
		ok, err := m.closeExposure(ctx, e.TenantID, e, idleReason(e), now)
		if err != nil {
			m.log.Warn("cannot close an idle exposure", "exposure_id", e.ID, "err", err)
			continue
		}
		if !ok {
			continue
		}
		n++
		// The owning run is told; a workspace already gone has no run to
		// tell (its release told it).
		if r, err := m.store.WorkspaceGet(ctx, e.TenantID, e.WorkspaceID); err == nil {
			m.tellClosed(ctx, r, e, idleReason(e))
		}
	}
	m.sweepParked(ctx)
	if _, err := m.store.WorkspaceExposurePurgeClosed(ctx, now.Add(-closedExposureKeep)); err != nil {
		m.log.Warn("cannot purge closed exposures", "err", err)
	}
	m.sweepExpiredMembers(ctx)
	m.sweepSurfaceMedia(ctx)
	return n, nil
}

// ExposureIdleTimeout is page e's idle timeout: its own, else the
// operator's.
func (m *Manager) ExposureIdleTimeout(e store.WorkspaceExposure) time.Duration {
	if e.IdleTimeoutS != nil {
		return time.Duration(*e.IdleTimeoutS) * time.Second
	}
	return m.expose.IdleTimeout
}

// ExposureDeadline is when live page e closes idle: its last use plus its
// idle timeout, or its lease's end when that is later (RFC HI §4): its
// viewers' lease counts too (RFC IH D14).
//
// A persistent surface's idle bound is workspace.surface.persist's
// idle_close_s instead (RFC IH §6.13.5): nobody opened it, no run held it
// and no event reached it for that long.
func (m *Manager) ExposureDeadline(e store.WorkspaceExposure) time.Time {
	idle := m.ExposureIdleTimeout(e)
	if e.IsPersistent() {
		idle = max(idle, m.persist.IdleClose)
	}
	at := e.LastUsedAt.Add(idle)
	if l := e.LatestLease(); l != nil && l.After(at) {
		at = *l
	}
	return at
}

// ExposureState is the state of page id for its own user (RFC HI §4): the
// row, live or closed; for a member of a shared surface (RFC IH §6.3) the
// live row only, with MemberRole set. Every case the route refuses as unknown (another
// user's or tenant's, an unknown id, workspace.expose off) is
// ErrExposureNotFound. A live page past its idle deadline is closed now, as
// the route would close it, so the answer never reads live past it, except
// a surface whose channels cannot be dropped, which stays live (and reads
// so) until a later close manages it. It never counts as a use of the page.
func (m *Manager) ExposureState(ctx context.Context, tenantID, userID, id string) (store.WorkspaceExposure, error) {
	if !m.expose.Enabled || userID == "" || !validExposureID(id) {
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
	if e.TenantID != tenantID {
		return store.WorkspaceExposure{}, ErrExposureNotFound
	}
	role := ""
	if e.UserID != userID {
		// A member reads a live shared surface's state (RFC IH §6.3); a
		// closed one's entries went with its close, so it reads as unknown.
		if !e.Live() {
			return store.WorkspaceExposure{}, ErrExposureNotFound
		}
		if role, err = m.memberRole(ctx, e, userID); err != nil {
			return store.WorkspaceExposure{}, err
		}
		if role == "" {
			return store.WorkspaceExposure{}, ErrExposureNotFound
		}
	}
	e, err = m.exposureStateOf(ctx, tenantID, id, e)
	e.MemberRole = role
	return e, err
}

// exposureStateOf is ExposureState's answer for an admitted caller: e,
// closed first when past its idle deadline.
func (m *Manager) exposureStateOf(ctx context.Context, tenantID, id string, e store.WorkspaceExposure) (store.WorkspaceExposure, error) {
	now := m.now().UTC()
	if e.Live() && now.After(m.ExposureDeadline(e)) {
		ok, err := m.closeExposure(ctx, tenantID, e, idleReason(e), now)
		if errors.Is(err, errSurfaceChannelsKept) {
			// A surface whose channels cannot drop stays live until a
			// later close manages it; its state reads as it is.
			m.log.Warn("cannot close an idle surface: its channels could not be dropped", "exposure_id", id, "err", err)
			return m.withOwner(ctx, e), nil
		}
		if err != nil {
			return store.WorkspaceExposure{}, err
		}
		if ok {
			if r, err := m.store.WorkspaceGet(ctx, tenantID, e.WorkspaceID); err == nil {
				m.tellClosed(ctx, r, e, idleReason(e))
			}
		}
		if e, err = m.store.WorkspaceExposureGet(ctx, tenantID, id); err != nil {
			return store.WorkspaceExposure{}, err
		}
	}
	return m.withOwner(ctx, e), nil
}

// UserExposures lists the user's live pages, those past their idle deadline
// left out (the sweep closes them).
func (m *Manager) UserExposures(ctx context.Context, tenantID, userID string) ([]store.WorkspaceExposure, error) {
	if !m.expose.Enabled || userID == "" {
		return []store.WorkspaceExposure{}, nil
	}
	list, err := m.store.WorkspaceExposureListByUser(ctx, tenantID, userID)
	if err != nil {
		return nil, err
	}
	now := m.now()
	out := make([]store.WorkspaceExposure, 0, len(list))
	for _, e := range list {
		if e.TenantID != tenantID || e.UserID != userID || now.After(m.ExposureDeadline(e)) {
			continue
		}
		out = append(out, m.withOwner(ctx, e))
	}
	return out, nil
}

// withOwner fills a row from before RFC HI, which names no workspace or run,
// from its workspace's row while that exists.
func (m *Manager) withOwner(ctx context.Context, e store.WorkspaceExposure) store.WorkspaceExposure {
	if e.WorkspaceName != "" {
		return e
	}
	if r, err := m.store.WorkspaceGet(ctx, e.TenantID, e.WorkspaceID); err == nil {
		e.WorkspaceName, e.RunID = r.Name, r.OwnerRunID
	}
	return e
}

// dropExposures closes a workspace's exposures; a failure is logged, since
// the route refuses a workspace that is not ready whatever its rows say.
// keep names the persistent surfaces a park keeps (RFC IH §6.13.2), and
// persistReason is why any other persistent surface closes ("" for
// released).
func (m *Manager) dropExposures(ctx context.Context, r store.WorkspaceRow, keep map[string]bool, persistReason string) {
	m.dropExposuresKeeping(ctx, r, SurfaceReleased, persistReason, keep)
}

// closeLostPages closes the pages of a workspace whose worker went away,
// telling its run surface_closed with the reason lost (ruling Q6). The
// route already refuses a workspace that is not ready; this tells the run
// and closes the rows. It returns each page the workspace showed and
// whether it stayed live, for the run's workspace_lost.
func (m *Manager) closeLostPages(ctx context.Context, r store.WorkspaceRow) []SurfaceState {
	return m.dropExposuresKeeping(ctx, r, SurfaceLost, "", nil)
}

// dropExposuresKeeping closes r's exposures, telling its run why, but those
// keep names. A parked surface outlives a lost worker (RFC IH §6.13.5): it
// is kept too. persistReason, when set, is why a persistent surface closes
// instead of reason. It returns each exposure it found and whether that
// page is still live after it.
func (m *Manager) dropExposuresKeeping(ctx context.Context, r store.WorkspaceRow, reason, persistReason string, keep map[string]bool) []SurfaceState {
	list, err := m.store.WorkspaceExposureListByWorkspace(ctx, r.TenantID, r.ID)
	if err != nil {
		m.log.Warn("cannot list a released workspace's exposures", "workspace_id", r.ID, "err", err)
		return nil
	}
	pages := make([]SurfaceState, 0, len(list))
	for _, e := range list {
		if keep[e.ID] || (reason == SurfaceLost && e.Parked()) {
			pages = append(pages, SurfaceState{ExposureID: e.ID, Kept: true})
			continue
		}
		reason := reason
		if e.IsPersistent() && persistReason != "" {
			reason = persistReason
		}
		ok, err := m.closeExposure(ctx, r.TenantID, e, reason, m.now())
		if errors.Is(err, errSurfaceChannelsKept) && reason == SurfaceLost {
			// A lost workspace keeps its row and its declaration, and is
			// ready again when its worker comes back: closing the page here
			// would leave events, input and state declared with no live
			// tree behind them, and the link would then let a program
			// publish on them as the person. The page stays live instead,
			// so the refusal stands while the workspace is lost (the route
			// serves no page then) and after; the idle sweep retries the
			// drop and closes it once the drop goes through.
			m.log.Warn("cannot drop a lost workspace's surface channels; its page stays live until a later close drops them", "exposure_id", e.ID, "err", err)
			pages = append(pages, SurfaceState{ExposureID: e.ID, Kept: true})
			continue
		}
		if errors.Is(err, errSurfaceChannelsKept) {
			// The workspace (released, parked) is going away: the page
			// closes all the same. A release drops the channels left with
			// the workspace's, and a park clears its declaration.
			m.log.Warn("cannot drop a closing surface's channels", "exposure_id", e.ID, "err", err)
			ok, err = m.store.WorkspaceExposureClose(ctx, r.TenantID, e.ID, reason, m.now())
		}
		if err != nil {
			// The row could not be closed: it reads live still.
			m.log.Warn("cannot close a released workspace's exposure", "exposure_id", e.ID, "err", err)
			pages = append(pages, SurfaceState{ExposureID: e.ID, Kept: true})
			continue
		}
		pages = append(pages, SurfaceState{ExposureID: e.ID})
		if ok {
			m.tellClosed(ctx, r, e, reason)
		}
	}
	return pages
}

// closeExposure closes live page e of tenantID for reason. A FluidUI
// surface's channels go first (dropSurfaceChannels), whichever path closes
// it; when they cannot, the page is left live and the error returned
// (errSurfaceChannelsKept), so the link's refusal on them still stands.
// Reports whether this call closed it, as WorkspaceExposureClose.
//
// A parked surface's workspace declares none of its channels, which it
// kept through the park: they go once it closed. A persistent surface's
// close is audited, with its reason (RFC IH §6.13.7).
func (m *Manager) closeExposure(ctx context.Context, tenantID string, e store.WorkspaceExposure, reason string, at time.Time) (bool, error) {
	return m.closeExposureBy(ctx, tenantID, e, reason, at, "", "")
}

// closeExposureBy is closeExposure for a named closer: by ("person <id>",
// "operator <id>") and subject are the audit's actor, and a page that is
// not persistent is audited too.
func (m *Manager) closeExposureBy(ctx context.Context, tenantID string, e store.WorkspaceExposure, reason string, at time.Time, by, subject string) (bool, error) {
	if e.FluidTree != nil {
		if err := m.dropSurfaceChannels(ctx, tenantID, e); err != nil {
			return false, err
		}
	}
	ok, err := m.store.WorkspaceExposureClose(ctx, tenantID, e.ID, reason, at)
	if err != nil || !ok {
		return ok, err
	}
	if e.Parked() {
		m.dropParkedChannels(ctx, e)
	}
	if e.IsPersistent() || by != "" {
		m.recordPersist(e, "surface_closed", by, subject, reason)
	}
	return ok, nil
}

// newExposureID mints an exposure id: 24 hex digits (P9 plan §3.3).
func newExposureID() (string, error) {
	var b [12]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// validExposureID: 24 lower-case hex digits, so nothing else reaches a query.
func validExposureID(id string) bool {
	if len(id) != 24 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// maxExposureRequest bounds what one request through an exposure may send
// (its headers and body): streamed, never held, but not without end.
const maxExposureRequest = 1 << 30

// DialExposure opens a byte stream to the exposure's port in its workspace,
// for one HTTP request of the route. The workspace row is the one
// OpenExposure returned. The worker reaches the port only when a running
// server of the workspace declared it and, on the host engine, its own
// processes listen on it (#2917): everything else is port_not_served.
func (m *Manager) DialExposure(ctx context.Context, r store.WorkspaceRow, port int) (io.ReadWriteCloser, error) {
	t, err := m.Tunnel(ctx, r, port, maxExposureRequest, 0)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// SurfaceClosed is a page that went (RFC GW D24): the owning run's stream is
// told, by SetSurfaceNotifier's function.
type SurfaceClosed struct {
	ExposureID string
	// Reason is unexposed, released or idle.
	Reason string
}

// The reasons a page goes, as its run is told and its row records.
const (
	SurfaceUnexposed = store.WorkspaceExposureClosedUnexposed
	// SurfaceLost: the workspace's worker went away (RFC GW P12 ruling Q6).
	SurfaceLost     = store.WorkspaceExposureClosedLost
	SurfaceReleased = store.WorkspaceExposureClosedReleased
	SurfaceIdle     = store.WorkspaceExposureClosedIdle
)

// SurfaceParkedNotice is the reason a SurfaceClosed carries when the page
// did not close but parked, outliving its run (RFC IH §6.13.2): the run is
// told surface_parked, not surface_closed.
const SurfaceParkedNotice = "parked"

// SurfaceNotifier tells the run ownerRunID that one of its pages went; ctx
// is the closer's (the run's own tool call, or a sweep's).
type SurfaceNotifier func(ctx context.Context, ownerRunID string, c SurfaceClosed)

// SetSurfaceNotifier sets who is told of a page's close. Boot wiring only.
func (m *Manager) SetSurfaceNotifier(fn SurfaceNotifier) { m.surfaceClosed = fn }

// tellClosed tells the owning run of workspace r that page e went.
//
// A parked surface has no run to tell; nor is a run of another agent that
// holds its durable workspace now told of a page it never showed.
func (m *Manager) tellClosed(ctx context.Context, r store.WorkspaceRow, e store.WorkspaceExposure, reason string) {
	if m.surfaceClosed == nil || r.OwnerKind != store.WorkspaceOwnerRun || r.OwnerRunID == "" || e.Parked() ||
		(e.RunID != "" && e.RunID != r.OwnerRunID) {
		return
	}
	m.surfaceClosed(ctx, r.OwnerRunID, SurfaceClosed{ExposureID: e.ID, Reason: reason})
}
