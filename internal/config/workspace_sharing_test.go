package config

import (
	"strings"
	"testing"
)

// resolvedSharing is workspace.surface.sharing absent, resolved: off, at the
// RFC IH D20 defaults.
var resolvedSharing = WorkspaceSurfaceSharing{MaxMembers: 32, MaxMemberTTLS: 7 * 86400,
	MaxEventsPerMemberPerMinute: 30, MaxWakesPerMemberPerMinute: 6, MaxConnectionsPerMember: 4}

// Written, the sharing block keeps what it says and its unset keys take
// the defaults; resolving never writes into the loaded config.
func TestWorkspaceSurfaceSharing_KeepsWhatIsWrittenAndDefaultsTheRest(t *testing.T) {
	cfg, err := loadConversion(t, "workspace:\n  surface:\n    enabled: true\n    sharing:\n      enabled: true\n      max_members: 5\n      allow_with_feeds: true\n")
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Workspace.Resolved().Surface.Sharing
	want := WorkspaceSurfaceSharing{Enabled: true, MaxMembers: 5, MaxMemberTTLS: 7 * 86400,
		MaxEventsPerMemberPerMinute: 30, MaxWakesPerMemberPerMinute: 6, MaxConnectionsPerMember: 4, AllowWithFeeds: true}
	if got != want {
		t.Fatalf("resolved = %+v, want %+v", got, want)
	}
	if cfg.Workspace.Surface.Sharing.MaxMemberTTLS != 0 {
		t.Fatal("resolving wrote the defaults into the loaded config")
	}
}

func TestWorkspaceSurfaceSharing_RefusesOutOfRangeAndUnknownKeys(t *testing.T) {
	for _, c := range []struct{ block, want string }{
		{"      max_members: -1\n", "workspace.surface.sharing.max_members: -1 is out of range"},
		{"      max_members: 1001\n", "workspace.surface.sharing.max_members: 1001 is out of range"},
		{"      max_member_ttl_s: 7776001\n", "workspace.surface.sharing.max_member_ttl_s: 7776001 is out of range"},
		{"      max_events_per_member_per_minute: -5\n", "max_events_per_member_per_minute: -5 is out of range"},
		{"      max_wakes_per_member_per_minute: 6001\n", "max_wakes_per_member_per_minute: 6001 is out of range"},
		{"      max_connections_per_member: 1025\n", "max_connections_per_member: 1025 is out of range"},
		{"      co_owners: true\n", `workspace.surface.sharing: unknown key "co_owners"`},
	} {
		_, err := loadConversion(t, "workspace:\n  surface:\n    enabled: true\n    sharing:\n      enabled: true\n"+c.block)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want %q", c.block, err, c.want)
		}
	}
}
