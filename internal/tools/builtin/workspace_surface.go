package builtin

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// surfaceOpened is the surface event expose puts on the run's own stream
// (RFC GW §5.3, D24): only what the RFC names, never a credential or a host
// path.
func surfaceOpened(name string, id, title, kind string, idle time.Duration) providers.Event {
	s := &providers.SurfaceInfo{ExposureID: id, Workspace: name, Title: title, Kind: kind, BasePath: lifecycle.ExposurePrefix(id)}
	if idle > 0 {
		at := time.Now().UTC().Add(idle)
		s.ExpiresAt = &at
	}
	return providers.Event{Type: providers.EventSurface, Surface: s}
}

// SurfaceNotifier tells a run that one of its pages went (RFC GW D24). When
// the closer is the run itself (its own tool call: unexpose, release), the
// event goes on its stream, which also records it; otherwise (a sweep, the
// run's end) it is appended to the run's transcript, which a re-attached
// stream reads, as an operator's retune is. A sub-agent's page is its own
// run's: a sub-agent's stream is its own (RFC GW D24, the run's stream).
func SurfaceNotifier(st store.Store) lifecycle.SurfaceNotifier {
	return func(ctx context.Context, ownerRunID string, c lifecycle.SurfaceClosed) {
		if c.Reason == lifecycle.SurfaceParkedNotice {
			// A persistent surface parked: it outlives the run (RFC IH
			// §6.13.2), so it is not told closed.
			tellRun(ctx, st, ownerRunID, providers.Event{Type: providers.EventSurfaceParked,
				Surface: &providers.SurfaceInfo{ExposureID: c.ExposureID}})
			return
		}
		tellRun(ctx, st, ownerRunID, providers.Event{Type: providers.EventSurfaceClosed,
			Surface: &providers.SurfaceInfo{ExposureID: c.ExposureID, Reason: c.Reason}})
	}
}

// WorkspaceStateNotifier tells a run that one of its workspaces was lost or
// is ready again (workspace_lost, workspace_ready), whether or not it showed
// a page, delivered as SurfaceNotifier delivers surface_closed. The appended
// row is also what the run's next model call reads its line from
// (WorkspaceNoteLines), so a run on another replica, or resumed, is told too.
func WorkspaceStateNotifier(st store.Store) lifecycle.WorkspaceStateNotifier {
	return func(ctx context.Context, ownerRunID string, c lifecycle.WorkspaceStateChange) {
		typ := providers.EventWorkspaceLost
		if c.State == store.WorkspaceReady {
			typ = providers.EventWorkspaceReady
		}
		info := &providers.WorkspaceStateInfo{Workspace: c.Name}
		for _, s := range c.Surfaces {
			info.Surfaces = append(info.Surfaces, providers.WorkspaceSurfaceState{ExposureID: s.ExposureID, PageKept: s.Kept})
		}
		tellRun(ctx, st, ownerRunID, providers.Event{Type: typ, WorkspaceState: info})
	}
}

// tellRun puts ev on run ownerRunID's own stream when the caller is that run
// (its stream also records it), and otherwise appends it to the run's
// transcript.
func tellRun(ctx context.Context, st store.Store, ownerRunID string, ev providers.Event) {
	if tools.HasEventEmitter(ctx) && tools.RunID(ctx) == ownerRunID {
		tools.EventEmitter(ctx)(ev)
		return
	}
	if st == nil || ownerRunID == "" {
		return
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if err := st.AppendEvent(context.WithoutCancel(ctx), ownerRunID, string(ev.Type), payload); err != nil {
		slog.WarnContext(ctx, "workspace: cannot record a workspace's change on its run", "run_id", ownerRunID, "event", ev.Type, "err", err)
	}
}
