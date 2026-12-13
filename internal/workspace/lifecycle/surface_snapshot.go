package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
)

// ErrNoSnapshot: the workspace's worker draws no surface snapshot. It runs
// the host engine, or its session image lacks the browser or the snapshot
// driver (no surface-snapshot label).
var ErrNoSnapshot = errors.New("this workspace's worker draws no surface snapshot: it needs a container-engine worker whose session image carries the browser and the snapshot driver")

// SurfaceSnapshot draws a surface's page from bundle in the browser session
// of the run's own workspace (RFC IE §4.2) and returns the driver's report
// and the PNG. args must already be checked; the worker checks them again.
// A shared name is refused: a snapshot is the owner's. The worker must
// report the surface-snapshot label on the container engine; one attached
// to this replica that does not is refused before the op is sent.
func (m *Manager) SurfaceSnapshot(ctx context.Context, o Owner, name string, args workspace.SurfaceSnapshotArgs, bundle []byte) (workspace.SurfaceSnapshotResult, error) {
	if _, _, shared := SplitShared(name); shared {
		return workspace.SurfaceSnapshotResult{}, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	if len(bundle) > workspace.MaxSnapshotBundle {
		return workspace.SurfaceSnapshotResult{}, fmt.Errorf("the page's bundle is over %d MiB", workspace.MaxSnapshotBundle>>20)
	}
	r, err := m.ready(ctx, o, name, false)
	if err != nil {
		return workspace.SurfaceSnapshotResult{}, err
	}
	for _, info := range m.disp.Workers() {
		if info.ID == r.WorkerID && (info.Engine != workspace.EngineContainer || !slices.Contains(info.Labels, workspace.LabelSurfaceSnapshot)) {
			return workspace.SurfaceSnapshotResult{}, ErrNoSnapshot
		}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return workspace.SurfaceSnapshotResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, workspace.SnapshotTimeout+screenshotGrace)
	defer cancel()
	res, err := m.disp.Do(ctx, r.WorkerID, dispatch.Request{TenantID: r.TenantID, UserID: r.UserID, WorkspaceID: r.ID, Op: workspace.OpSurfaceSnapshot,
		Args: raw, Input: bytes.NewReader(bundle), MaxOutput: workspace.MaxSnapshotHeader + workspace.MaxScreenshotBytes})
	if err != nil {
		return workspace.SurfaceSnapshotResult{}, err
	}
	return workspace.ParseSnapshotOutput(res.Output)
}
