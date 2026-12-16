package config

import (
	"strings"
	"testing"
)

// resolvedPersist is workspace.surface.persist absent, resolved: off, at
// the RFC IH D32 defaults.
var resolvedPersist = WorkspaceSurfacePersist{MaxPerUser: 4, IdleCloseS: 7 * 86400, MaxAssetMB: 16, MaxStartsPerHour: 6}

// Written, the persist block keeps what it says and its unset keys take the
// defaults; resolving never writes into the loaded config.
func TestWorkspaceSurfacePersist_KeepsWhatIsWrittenAndDefaultsTheRest(t *testing.T) {
	cfg, err := loadConversion(t, "workspace:\n  surface:\n    enabled: true\n    persist:\n      enabled: true\n      max_per_user: 2\n")
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Workspace.Resolved().Surface.Persist
	want := WorkspaceSurfacePersist{Enabled: true, MaxPerUser: 2, IdleCloseS: 7 * 86400, MaxAssetMB: 16, MaxStartsPerHour: 6}
	if got != want {
		t.Fatalf("resolved = %+v, want %+v", got, want)
	}
	if cfg.Workspace.Surface.Persist.IdleCloseS != 0 {
		t.Fatal("resolving wrote the defaults into the loaded config")
	}
}

func TestWorkspaceSurfacePersist_RefusesOutOfRangeAndUnknownKeys(t *testing.T) {
	for _, c := range []struct{ block, want string }{
		{"      max_per_user: -1\n", "workspace.surface.persist.max_per_user: -1 is out of range"},
		{"      idle_close_s: 7776001\n", "workspace.surface.persist.idle_close_s: 7776001 is out of range"},
		{"      max_asset_mb: 257\n", "workspace.surface.persist.max_asset_mb: 257 is out of range"},
		{"      max_starts_per_hour: 61\n", "workspace.surface.persist.max_starts_per_hour: 61 is out of range"},
		{"      forever: true\n", `workspace.surface.persist: unknown key "forever"`},
	} {
		_, err := loadConversion(t, "workspace:\n  surface:\n    enabled: true\n    persist:\n      enabled: true\n"+c.block)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want %q", c.block, err, c.want)
		}
	}
}
