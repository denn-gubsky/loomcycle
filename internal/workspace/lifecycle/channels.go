package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// A workspace's declared channels (RFC HL P2): the declaration lives on the
// row; the channels' messages and cursors live in the channel store under
// _ws/<id>/, and go when the declaration stops naming them, when the
// workspace is removed and when a durable one is parked (ruling 2).

var (
	// ErrLinkOverMCP: a workspace opened over the MCP server declares no
	// channels (RFC HL P2, ruling 3): nothing listens there.
	ErrLinkOverMCP = errors.New("channels are declared inside a run; over the MCP server a workspace has none")
	// ErrChannelsBusy: the declaration changed between the read and the
	// write (another call of the run declared first).
	ErrChannelsBusy = errors.New("the workspace's channels changed while they were written; try again")
	// ErrNoLink: the workspace's worker gives its programs no link, so
	// channels declared on it would carry nothing from them.
	ErrNoLink = errors.New("the workspace's worker gives its programs no link (an older worker, or an engine without it); release the workspace and open it again with channels, which places it on a worker that has the link")
)

// SetChannels replaces the declaration of the run's ready workspace r with
// decl, already checked (workspacelink.ParseDeclaration); nil or empty
// declares none. A compare-and-set from r's declaration: ErrChannelsBusy
// when it moved since r was read. A channel the new declaration no longer
// names is dropped at once, its messages and every cursor (ruling 12); a
// declaration of none drops the workspace's channels, _runtime included.
// The drop follows the write, so the link (which checks the declaration)
// has stopped taking publishes on the channel first. A failed drop is
// logged; what it left goes with the workspace's other channels at its
// release. Returns r as written.
func (m *Manager) SetChannels(ctx context.Context, r store.WorkspaceRow, decl store.WorkspaceChannels) (store.WorkspaceRow, error) {
	if r.OwnerKind == store.WorkspaceOwnerPrincipal {
		return store.WorkspaceRow{}, ErrLinkOverMCP
	}
	if r.State != store.WorkspaceReady {
		return store.WorkspaceRow{}, fmt.Errorf("%w: %q is %s", ErrNotReady, r.Name, r.State)
	}
	// Declaring none needs no link; dropping a declaration always works.
	if len(decl) > 0 && m.disp.Lacks(r.WorkerID, workspace.LinkLabel) {
		return store.WorkspaceRow{}, ErrNoLink
	}
	if err := m.guardParkedChannels(ctx, r, decl); err != nil {
		return store.WorkspaceRow{}, err
	}
	var to *store.WorkspaceChannels
	if len(decl) > 0 {
		to = &decl
	}
	ok, err := m.store.WorkspaceSetChannels(ctx, r.TenantID, r.ID, r.Channels, to)
	if err != nil {
		return store.WorkspaceRow{}, err
	}
	if !ok {
		return store.WorkspaceRow{}, ErrChannelsBusy
	}
	m.dropUndeclared(ctx, r, to)
	r.Channels = to
	return r, nil
}

// dropUndeclared drops the channels r declared that to, now written, no
// longer names; a declaration of none drops every channel of the workspace.
func (m *Manager) dropUndeclared(ctx context.Context, r store.WorkspaceRow, to *store.WorkspaceChannels) {
	if r.Channels == nil {
		return
	}
	if to == nil {
		// A parked surface keeps its own channels through another run's
		// declarations (RFC IH §6.13.2). When whether there is one cannot
		// be read, nothing is dropped now: the next release drops it all.
		kept, err := m.parkedSurfaceIDs(ctx, r)
		if err != nil {
			m.log.Warn("cannot read whether a workspace keeps a parked surface; its channels are left to its release", "workspace_id", r.ID, "err", err)
			return
		}
		m.dropChannelsKeeping(ctx, r, kept)
		return
	}
	for name := range *r.Channels {
		if _, kept := (*to)[name]; kept {
			continue
		}
		if _, err := m.store.ChannelDropWorkspaceChannel(ctx, r.TenantID, wsspec.StoredName(r.ID, name)); err != nil {
			m.log.Warn("cannot drop a channel the workspace no longer declares", "workspace_id", r.ID, "channel", name, "err", err)
		}
	}
}

// surfaceChannelTries bounds dropSurfaceChannels' compare-and-set retries
// against a declaration another call keeps moving.
const surfaceChannelTries = 3

// errSurfaceChannelsKept marks a close refused because the surface's
// channels could not be dropped: its page is left live.
var errSurfaceChannelsKept = errors.New("a surface's channels could not be dropped; its page stays open")

// dropSurfaceChannels takes the channels of FluidUI surface e
// (fluid.Channels) out of its workspace's declaration, and drops them,
// because its page is about to close. Whatever closes the page comes here
// (op=unexpose, the idle close, a release, a lost worker): the link refuses
// a program on a surface's channels only while a live exposure holds the
// tree, so a channel left declared after the page went would let a program
// publish on what the run reads as its person's events. It runs before the
// close, so the stored state never has the channels declared without a live
// tree behind them; a failure is returned, and the caller leaves the page
// live (the refusal standing) rather than close it.
//
// e is a copy read earlier: it is read again, and nothing is dropped unless
// it is still live and holds a tree. A surface that closed since, and
// another that opened, keep the newer one's channels. The workspace row is
// read again too, its declaration being newer than the caller's copy. No
// state or link check, unlike SetChannels: taking a channel out of a
// declaration is always allowed.
//
// One race is left: between the exposure's re-read and the declaration's
// compare-and-set, another call may close e and the run open a new surface
// whose channels are then declared; this drop then takes the new surface's
// channels. It fails closed: the new surface is live with its tree, so the
// link still refuses programs on those names, and its person's events have
// no channel until the surface is opened again.
func (m *Manager) dropSurfaceChannels(ctx context.Context, tenantID string, e store.WorkspaceExposure) error {
	var nf *store.ErrNotFound
	cur, err := m.store.WorkspaceExposureGet(ctx, tenantID, e.ID)
	if errors.As(err, &nf) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errSurfaceChannelsKept, err)
	}
	if !cur.Live() || cur.FluidTree == nil {
		return nil
	}
	for range surfaceChannelTries {
		r, err := m.store.WorkspaceGet(ctx, tenantID, e.WorkspaceID)
		if errors.As(err, &nf) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errSurfaceChannelsKept, err)
		}
		if r.Channels == nil {
			return nil
		}
		decl := store.WorkspaceChannels{}
		for name, ch := range *r.Channels {
			if !slices.Contains(fluid.Channels, name) {
				decl[name] = ch
			}
		}
		if len(decl) == len(*r.Channels) {
			return nil
		}
		var to *store.WorkspaceChannels
		if len(decl) > 0 {
			to = &decl
		}
		ok, err := m.store.WorkspaceSetChannels(ctx, r.TenantID, r.ID, r.Channels, to)
		if err != nil {
			return fmt.Errorf("%w: %w", errSurfaceChannelsKept, err)
		}
		if ok {
			m.dropUndeclared(ctx, r, to)
			return nil
		}
	}
	return fmt.Errorf("%w: %w", errSurfaceChannelsKept, ErrChannelsBusy)
}

// dropChannels drops every channel of the workspace, its messages, cursors
// and hook progress (B15). A failure is logged: once the row is gone the
// channel sweeper finds the prefix (SweepOrphanChannels).
func (m *Manager) dropChannels(ctx context.Context, tenantID, id string) {
	if _, err := m.store.ChannelDropPrefix(ctx, tenantID, wsspec.WorkspaceChannelPrefix(id)); err != nil {
		m.log.Warn("cannot drop a workspace's channels; the channel sweeper drops them once its row is gone", "workspace_id", id, "err", err)
	}
}

// parkedSurfaceIDs are the parked persistent surfaces of durable workspace
// r: the pages whose channels every drop of r's but its removal keeps.
func (m *Manager) parkedSurfaceIDs(ctx context.Context, r store.WorkspaceRow) (map[string]bool, error) {
	if r.Lifetime != store.WorkspaceLifetimeDurable {
		return nil, nil
	}
	list, err := m.store.WorkspaceExposureListByWorkspace(ctx, r.TenantID, r.ID)
	if err != nil {
		return nil, err
	}
	kept := map[string]bool{}
	for _, e := range list {
		if e.Parked() && e.IsPersistent() {
			kept[e.ID] = true
		}
	}
	return kept, nil
}

// dropChannelsKeeping is dropChannels for a parking workspace: the channels
// of each surface in kept stay, everything else of the workspace goes.
func (m *Manager) dropChannelsKeeping(ctx context.Context, r store.WorkspaceRow, kept map[string]bool) {
	if len(kept) == 0 {
		m.dropChannels(ctx, r.TenantID, r.ID)
		return
	}
	var names []string
	for id := range kept {
		names = append(names, surfaceKeptChannels(id)...)
	}
	if _, err := m.store.ChannelDropWorkspaceChannels(ctx, r.TenantID, wsspec.WorkspaceChannelPrefix(r.ID), names, true); err != nil {
		m.log.Warn("cannot drop a parked workspace's channels; its next release drops them", "workspace_id", r.ID, "err", err)
	}
}

// OrphanChannelStore is what SweepOrphanChannels needs of the store.
type OrphanChannelStore interface {
	ChannelOrphanWorkspacePrefixes(ctx context.Context, limit int) ([]store.ChannelPrefixRef, error)
	ChannelDropPrefix(ctx context.Context, tenantID, prefix string) (int, error)
}

// OrphanChannelSweepLimit bounds one sweep's prefixes: a pass drops at most
// this many workspaces' leftovers, the rest wait for the next pass.
const OrphanChannelSweepLimit = 100

// SweepOrphanChannels drops the channels of up to limit workspaces whose row
// is gone (B15): what a release left when its drop failed, or a row removed
// by a path that does not drop (a worker's reconciliation). Each prefix is
// dropped in the tenant it is stored under. Returns how many messages it
// deleted; a failed drop is joined into the error and the rest go on.
func SweepOrphanChannels(ctx context.Context, st OrphanChannelStore, limit int) (int, error) {
	refs, err := st.ChannelOrphanWorkspacePrefixes(ctx, limit)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, ref := range refs {
		d, err := st.ChannelDropPrefix(ctx, ref.TenantID, ref.Prefix)
		if err != nil {
			errs = append(errs, fmt.Errorf("drop %s in tenant %q: %w", ref.Prefix, ref.TenantID, err))
			continue
		}
		n += d
	}
	return n, errors.Join(errs...)
}

// LostNotifier publishes lost on a workspace's _runtime channel (RFC HL §4,
// plan B14): the workspace's row was just marked lost. It publishes nothing
// for a workspace without a declaration.
type LostNotifier func(ctx context.Context, r store.WorkspaceRow) error

// SetLostNotifier sets what tells a linked workspace's run that its worker
// went away. Boot wiring, only when workspace.link is on; until set, and
// when never set, no one is told.
func (m *Manager) SetLostNotifier(fn LostNotifier) { m.lostNotice.Store(&fn) }

// ReadyNotifier publishes ready on a workspace's _runtime channel: its row
// was just put back in service from lost. It publishes nothing for a
// workspace without a declaration.
type ReadyNotifier func(ctx context.Context, r store.WorkspaceRow) error

// SetReadyNotifier sets what tells a linked workspace's run that its worker
// came back with it. Boot wiring, beside SetLostNotifier; until set, no one
// is told on the channel (the run's workspace_ready event is told apart).
func (m *Manager) SetReadyNotifier(fn ReadyNotifier) { m.readyNotice.Store(&fn) }

// markedLost follows the compare-and-set that marked r lost, here (MarkLost)
// or at its worker's attach (dispatch's markAbsentLost): the one caller whose
// set won, so of several replicas only one closes the pages and publishes
// lost. A lost the store cannot take is logged: the agent then learns it
// when the workspace refuses its next op. Its run is told workspace_lost
// whether or not the workspace showed a page.
func (m *Manager) markedLost(ctx context.Context, r store.WorkspaceRow) {
	pages := m.closeLostPages(ctx, r)
	m.tellState(ctx, r, store.WorkspaceLost, pages)
	if r.Channels == nil || len(*r.Channels) == 0 {
		return
	}
	fn := m.lostNotice.Load()
	if fn == nil {
		return
	}
	if err := (*fn)(ctx, r); err != nil {
		m.log.Warn("cannot tell a linked workspace's run that it is lost", "workspace_id", r.ID, "err", err)
	}
}
