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
		m.dropChannels(ctx, r.TenantID, r.ID)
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

// dropSurfaceChannels takes a FluidUI surface's channels (fluid.Channels)
// out of workspace id's declaration, and drops them, because its page is
// about to close. Whatever closes the page comes here (op=unexpose, the
// idle close, a release, a lost worker): the link refuses a program on a
// surface's channels only while a live exposure holds the tree, so a
// channel left declared after the page went would let a program publish
// on what the run reads as its person's events. It runs before the close,
// so no moment has the channels declared without that refusal standing.
// The row is read again, not taken from the caller, whose copy may predate
// the surface's declaration. No state or link check, unlike SetChannels:
// taking a channel out of a declaration is always allowed. A failure is
// logged: the workspace's release drops what is left.
func (m *Manager) dropSurfaceChannels(ctx context.Context, tenantID, id string) {
	for range surfaceChannelTries {
		r, err := m.store.WorkspaceGet(ctx, tenantID, id)
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return
		}
		if err != nil {
			m.log.Warn("cannot read a workspace to drop its surface's channels", "workspace_id", id, "err", err)
			return
		}
		if r.Channels == nil {
			return
		}
		decl := store.WorkspaceChannels{}
		for name, ch := range *r.Channels {
			if !slices.Contains(fluid.Channels, name) {
				decl[name] = ch
			}
		}
		if len(decl) == len(*r.Channels) {
			return
		}
		var to *store.WorkspaceChannels
		if len(decl) > 0 {
			to = &decl
		}
		ok, err := m.store.WorkspaceSetChannels(ctx, r.TenantID, r.ID, r.Channels, to)
		if err != nil {
			m.log.Warn("cannot drop a closed surface's channels", "workspace_id", id, "err", err)
			return
		}
		if ok {
			m.dropUndeclared(ctx, r, to)
			return
		}
	}
	m.log.Warn("cannot drop a closed surface's channels: the declaration kept moving", "workspace_id", id)
}

// dropChannels drops every channel of the workspace, its messages, cursors
// and hook progress (B15). A failure is logged: once the row is gone the
// channel sweeper finds the prefix (SweepOrphanChannels).
func (m *Manager) dropChannels(ctx context.Context, tenantID, id string) {
	if _, err := m.store.ChannelDropPrefix(ctx, tenantID, wsspec.WorkspaceChannelPrefix(id)); err != nil {
		m.log.Warn("cannot drop a workspace's channels; the channel sweeper drops them once its row is gone", "workspace_id", id, "err", err)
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

// markedLost follows the compare-and-set that marked r lost, here (MarkLost)
// or at its worker's attach (dispatch's markAbsentLost): the one caller whose
// set won, so of several replicas only one closes the pages and publishes
// lost. A lost the store cannot take is logged: the agent then learns it
// when the workspace refuses its next op.
func (m *Manager) markedLost(ctx context.Context, r store.WorkspaceRow) {
	m.closeLostPages(ctx, r)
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
