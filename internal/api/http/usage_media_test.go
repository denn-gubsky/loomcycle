package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A tenant operator reads its own tenant's media store whichever tenant it
// names, an admin any, and a member none.
func TestUsageMedia_IsConfinedToTheTenantAndItsOperator(t *testing.T) {
	ts, srv := usageReportServer(t, nil)
	seedToken(t, srv.store, "tok-alice", "acme", "alice", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, time.Time{})
	srv.SetSurfaceMediaRunning(SurfaceMediaRunning{Enabled: true, MaxTenantBytes: 3 << 20})
	srv.cfg().Workspace.Surface.Media.MaxTenantMB = 9 // a reload the tool does not see
	for tenant, size := range map[string]int{"acme": 100, "globex": 7} {
		data := make([]byte, size)
		sum := sha256.Sum256(data)
		if _, err := srv.store.SurfaceMediaPut(context.Background(), store.SurfaceMedia{TenantID: tenant, SHA256: hex.EncodeToString(sum[:]),
			MediaType: "image/png", Size: int64(size), Data: data}, 1000); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		bearer, query string
		want          usageMediaResponse
	}{
		{"tok-acme-op", "", usageMediaResponse{"acme", true, 100, 3 << 20}},
		{"tok-acme-op", "?tenant=globex", usageMediaResponse{"acme", true, 100, 3 << 20}},
		{"legacy-admin", "?tenant=globex", usageMediaResponse{"globex", true, 7, 3 << 20}},
		{"legacy-admin", "", usageMediaResponse{"", true, 0, 3 << 20}},
	} {
		code, body := bearerCall(t, ts, c.bearer, "GET", "/v1/_usage/media"+c.query, "")
		var got usageMediaResponse
		if err := json.Unmarshal([]byte(body), &got); code != http.StatusOK || err != nil || got != c.want {
			t.Errorf("%s %q: %d %s, want %+v", c.bearer, c.query, code, body, c.want)
		}
	}
	if code, body := bearerCall(t, ts, "tok-alice", "GET", "/v1/_usage/media", ""); code != http.StatusForbidden {
		t.Errorf("a member reads the tenant's media store: %d %s", code, body)
	}
}

func TestSurfaceMediaRunningFrom_IsWhatTheToolPinsWith(t *testing.T) {
	on := func(change func(*config.WorkspaceConfig)) SurfaceMediaRunning {
		w := config.WorkspaceConfig{Mode: config.WorkspaceModeLocal}
		w.Surface.Enabled, w.Surface.Media.Enabled = true, true
		change(&w)
		return SurfaceMediaRunningFrom(w)
	}
	const limit = int64(config.DefaultWorkspaceSurfaceMediaMaxTenantMB) << 20
	for name, c := range map[string]struct {
		change func(*config.WorkspaceConfig)
		want   SurfaceMediaRunning
	}{
		"all on":         {func(*config.WorkspaceConfig) {}, SurfaceMediaRunning{true, limit}},
		"a limit set":    {func(w *config.WorkspaceConfig) { w.Surface.Media.MaxTenantMB = 5 }, SurfaceMediaRunning{true, 5 << 20}},
		"media off":      {func(w *config.WorkspaceConfig) { w.Surface.Media.Enabled = false }, SurfaceMediaRunning{false, limit}},
		"surfaces off":   {func(w *config.WorkspaceConfig) { w.Surface.Enabled = false }, SurfaceMediaRunning{false, limit}},
		"workspaces off": {func(w *config.WorkspaceConfig) { w.Mode = "" }, SurfaceMediaRunning{false, limit}},
	} {
		if got := on(c.change); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}
