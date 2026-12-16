package http

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// A restored parked surface is held to this host's bounds as resolved: with
// workspace.surface.max_data_bytes and workspace.expose.max_idle_timeout_s
// unset, their defaults apply (64 KiB; the idle timeout's default), never
// 0, which would fall back to the largest data bound and refuse every idle
// timeout.
func TestSnapshotRestoreOptions_SurfaceBoundsAreTheResolvedDefaults(t *testing.T) {
	srv, _ := newGatedBatchServer(t, 1)
	srv.cfgHolder = config.NewHolder(&config.Config{})
	b := srv.snapshotRestoreOptions(context.Background(), false).SurfacePages
	if b == nil {
		t.Fatal("no surface bounds in the restore options")
	}
	if b.MaxDataBytes != config.DefaultWorkspaceSurfaceMaxDataBytes {
		t.Errorf("MaxDataBytes = %d; want the default %d", b.MaxDataBytes, config.DefaultWorkspaceSurfaceMaxDataBytes)
	}
	if b.MaxIdleTimeoutS != config.DefaultWorkspaceExposeIdleTimeoutS {
		t.Errorf("MaxIdleTimeoutS = %d; want the default %d", b.MaxIdleTimeoutS, config.DefaultWorkspaceExposeIdleTimeoutS)
	}
	if b.Feeds.MaxFeeds != config.DefaultWorkspaceSurfaceMaxFeeds || b.Feeds.MinIntervalS != config.DefaultWorkspaceSurfaceFeedMinIntervalS {
		t.Errorf("Feeds = %+v; want the defaults", b.Feeds)
	}
}
