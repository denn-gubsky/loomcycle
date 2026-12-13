package lifecycle

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// WorkspaceStateChange is a run's workspace that was lost or is ready again:
// the owning run's stream is told (workspace_lost, workspace_ready), and its
// next turn carries one line saying so. Only what the run already knows: the
// name it gave the workspace and the ids of the pages it published. Never a
// credential, a host path or a worker's address.
type WorkspaceStateChange struct {
	// State is store.WorkspaceLost or store.WorkspaceReady.
	State store.WorkspaceState
	// Name is the workspace's name in its run.
	Name string
	// Surfaces are the pages the workspace showed. On lost, Kept says
	// whether the page stayed live (its surface channels could not be
	// dropped) rather than closing with surface_closed, reason lost. On
	// ready, the pages still live, each Kept.
	Surfaces []SurfaceState
}

// SurfaceState is one page of a workspace whose state changed.
type SurfaceState struct {
	ExposureID string
	// Kept: the page is still live.
	Kept bool
}

// WorkspaceStateNotifier tells the run ownerRunID that one of its workspaces
// was lost or is ready again; ctx is the marker's (a sweep's, or a worker's
// attach).
type WorkspaceStateNotifier func(ctx context.Context, ownerRunID string, c WorkspaceStateChange)

// SetWorkspaceStateNotifier sets who is told of a workspace lost or ready
// again. Boot wiring only.
func (m *Manager) SetWorkspaceStateNotifier(fn WorkspaceStateNotifier) { m.stateChanged.Store(&fn) }

// markedReady follows the compare-and-set that put lost workspace r back in
// service at its worker's attach (dispatch's recoverLost): the one caller
// whose set won, so of several replicas only one tells the run, and a row
// already ready is never told again. A linked workspace also gets ready on
// its _runtime channel, after the lost markedLost published there, so a run
// that lost woke can wake again on the return.
func (m *Manager) markedReady(ctx context.Context, r store.WorkspaceRow) {
	m.tellRunReady(ctx, r)
	if r.Channels == nil || len(*r.Channels) == 0 {
		return
	}
	fn := m.readyNotice.Load()
	if fn == nil {
		return
	}
	if err := (*fn)(ctx, r); err != nil {
		m.log.Warn("cannot tell a linked workspace's run that it is ready again", "workspace_id", r.ID, "err", err)
	}
}

// tellRunReady tells r's owning run that r is ready again, with the pages
// still live.
func (m *Manager) tellRunReady(ctx context.Context, r store.WorkspaceRow) {
	if !m.tellsRun(r) {
		return
	}
	var pages []SurfaceState
	list, err := m.store.WorkspaceExposureListByWorkspace(ctx, r.TenantID, r.ID)
	if err != nil {
		m.log.Warn("cannot list a returned workspace's pages; its run is told it is ready without them", "workspace_id", r.ID, "err", err)
	}
	for _, e := range list {
		pages = append(pages, SurfaceState{ExposureID: e.ID, Kept: true})
	}
	m.tellState(ctx, r, store.WorkspaceReady, pages)
}

// tellsRun reports whether a change of r is told to a run: a notifier is set
// and a run owns r. A workspace no run owns (a principal's, a parked one)
// tells no one.
func (m *Manager) tellsRun(r store.WorkspaceRow) bool {
	return m.stateChanged.Load() != nil && r.OwnerKind == store.WorkspaceOwnerRun && r.OwnerRunID != ""
}

// tellState tells the owning run of workspace r that it is now state.
func (m *Manager) tellState(ctx context.Context, r store.WorkspaceRow, state store.WorkspaceState, pages []SurfaceState) {
	if !m.tellsRun(r) {
		return
	}
	(*m.stateChanged.Load())(ctx, r.OwnerRunID, WorkspaceStateChange{State: state, Name: r.Name, Surfaces: pages})
}
