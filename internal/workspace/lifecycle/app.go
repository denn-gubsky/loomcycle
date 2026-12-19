package lifecycle

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// AppHooks wire a workspace program's app address (RFC IO §4.1, §4.4) into
// the bookkeeping: whether an op's processes are given it, and the end of a
// workspace's binding when the workspace is released or parked.
type AppHooks struct {
	// Gives reports whether the processes op starts in r, for the run in
	// ctx, are given the app address (OpStart.api). Asked only for an op
	// that starts a process in a run's workspace.
	Gives func(ctx context.Context, r store.WorkspaceRow) bool
	// Offered reports whether a process on worker id would be served at its
	// address at all (dispatch.Dispatcher.ApiOffered): the engine rule of
	// RFC IO §4.5. Asked before Gives; unset offers nothing.
	Offered func(workerID string) bool
	// End is told each workspace whose program's binding ends here: a
	// release, a discard or a park. The worker drops the address with the
	// workspace's servers; this ends what the core holds for it.
	End func(r store.WorkspaceRow)
}

// SetApp sets the app address's hooks. Called at boot only when
// workspace.app is on; until then no op gives the address.
func (m *Manager) SetApp(h AppHooks) { m.app.Store(&h) }

// apiOp reports whether op, run in r, starts a process that is given the app
// address: a command, a server or a kernel's cell in a workspace a run
// holds, when the hook says so.
func (m *Manager) apiOp(ctx context.Context, r store.WorkspaceRow, op string) bool {
	h := m.app.Load()
	if h == nil || h.Gives == nil || r.OwnerKind != store.WorkspaceOwnerRun {
		return false
	}
	switch op {
	case workspace.OpExec, workspace.OpServerStart, workspace.OpRunCell:
		// The worker's engine first: no address where every call would be
		// refused (a host engine without the opt-in, or one serving more
		// than one person).
		return h.Offered != nil && h.Offered(r.WorkerID) && h.Gives(ctx, r)
	}
	return false
}

// appEnd tells the hook that r's binding ends.
func (m *Manager) appEnd(r store.WorkspaceRow) {
	if h := m.app.Load(); h != nil && h.End != nil {
		h.End(r)
	}
}
