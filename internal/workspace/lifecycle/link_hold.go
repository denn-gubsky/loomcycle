package lifecycle

// link_hold.go — whether a parked run's linked application still runs (RFC
// HL §5, B16, ruling 6): the question the hold asks at the run's idle
// deadline.

import (
	"context"
	"errors"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RunLinkedAppRunning reports whether run runID owns a ready workspace whose
// declaration has a from: app channel with wake, and a server started there
// with server_start is running now. The runtime's own _runtime channel does
// not count: its notices say the application ended, not that it runs. The
// server state is asked of the worker (server_logs), never remembered: the
// core keeps no record of servers. One call per such workspace, stopping at
// the first that runs one; a parked run asks only at its idle deadline. An
// unknown run holds nothing. A workspace whose worker cannot answer does not
// hide another's running server: the first failure is returned only when no
// workspace runs one, and the caller holds nothing then.
func (m *Manager) RunLinkedAppRunning(ctx context.Context, runID string) (bool, error) {
	if runID == "" {
		return false, nil
	}
	run, err := m.store.GetRun(ctx, runID)
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		return false, nil
	case err != nil:
		return false, err
	}
	rows, err := m.store.WorkspaceListByOwnerRun(ctx, run.TenantID, runID)
	if err != nil {
		return false, err
	}
	var firstErr error
	for _, r := range rows {
		if r.OwnerKind != store.WorkspaceOwnerRun || r.State != store.WorkspaceReady || !wakesOnApp(r.Channels) {
			continue
		}
		var ans workspace.ServerLogsAnswer
		if err := m.callRow(ctx, r, workspace.OpServerLogs, workspace.ServerLogsArgs{}, &ans); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, s := range ans.Servers {
			if s.Running {
				return true, nil
			}
		}
	}
	return false, firstErr
}

// wakesOnApp reports whether a declaration has a channel the application
// publishes on that wakes the run.
func wakesOnApp(d *store.WorkspaceChannels) bool {
	if d == nil {
		return false
	}
	for name, c := range *d {
		if name != wsspec.RuntimeChannel && c.From == store.WorkspaceChannelFromApp && c.Wake {
			return true
		}
	}
	return false
}
