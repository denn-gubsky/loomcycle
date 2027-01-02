package config

import "testing"

// What each sub-block of workspace.surface resolves to when absent: off, at
// its RFC's defaults (IR for media, IH D32 for persist, IH D20 for sharing).
// TestWorkspaceConfig_AbsentIsOffAtTheDefaults compares against them.
var (
	resolvedMedia   = WorkspaceSurfaceMedia{MaxPictureMB: 8, MaxVideoMB: 100, MaxAudioMB: 32, MaxSoundKB: 512, MaxSoundS: 10, MaxTenantMB: 2048, MaxSnapshotMB: 128}
	resolvedPersist = WorkspaceSurfacePersist{MaxPerUser: 4, IdleCloseS: 7 * 86400, MaxAssetMB: 16, MaxStartsPerHour: 6}
	resolvedSharing = WorkspaceSurfaceSharing{MaxMembers: 32, MaxMemberTTLS: 7 * 86400,
		MaxEventsPerMemberPerMinute: 30, MaxWakesPerMemberPerMinute: 6, MaxConnectionsPerMember: 4}
)

const surfaceYAML = transcriptionBase + "workspace:\n  surface:\n    enabled: true\n"

// Written, each sub-block keeps what it says and its unset keys take the
// defaults; resolving never writes into the loaded config.
func TestWorkspaceSurface_SubBlocksKeepWhatIsWrittenAndDefaultTheRest(t *testing.T) {
	cfg := mustLoadOn(t, surfaceYAML, `
    media: {enabled: true, video: true, max_picture_mb: 64, max_sound_s: 60, max_tenant_mb: 100}
    persist: {enabled: true, max_per_user: 2}
    sharing: {enabled: true, max_members: 5, allow_with_feeds: true}
`)
	media, persist, sharing := resolvedMedia, resolvedPersist, resolvedSharing
	media.Enabled, media.Video, media.MaxPictureMB, media.MaxSoundS, media.MaxTenantMB = true, true, 64, 60, 100
	persist.Enabled, persist.MaxPerUser = true, 2
	sharing.Enabled, sharing.MaxMembers, sharing.AllowWithFeeds = true, 5, true
	got := cfg.Workspace.Resolved().Surface
	if got.Media != media {
		t.Errorf("media = %+v, want %+v", got.Media, media)
	}
	if got.Persist != persist {
		t.Errorf("persist = %+v, want %+v", got.Persist, persist)
	}
	if got.Sharing != sharing {
		t.Errorf("sharing = %+v, want %+v", got.Sharing, sharing)
	}
	if s := cfg.Workspace.Surface; s.Media.MaxAudioMB != 0 || s.Persist.IdleCloseS != 0 || s.Sharing.MaxMemberTTLS != 0 {
		t.Errorf("resolving wrote the defaults into the loaded config: %+v", s)
	}
}

func TestWorkspaceSurface_SubBlocksRefuseOutOfRangeAndUnknownKeys(t *testing.T) {
	refuseTexts(t, surfaceYAML, [][2]string{
		{"    media: {max_picture_mb: 65}\n", "workspace.surface.media.max_picture_mb: 65 is out of range"},
		{"    media: {max_picture_mb: -1}\n", "workspace.surface.media.max_picture_mb: -1 is out of range"},
		{"    media: {max_video_mb: 2049}\n", "workspace.surface.media.max_video_mb: 2049 is out of range"},
		{"    media: {max_audio_mb: 513}\n", "workspace.surface.media.max_audio_mb: 513 is out of range"},
		{"    media: {max_sound_kb: 4097}\n", "workspace.surface.media.max_sound_kb: 4097 is out of range"},
		{"    media: {max_sound_s: 61}\n", "workspace.surface.media.max_sound_s: 61 is out of range"},
		{"    media: {max_tenant_mb: 1048577}\n", "workspace.surface.media.max_tenant_mb: 1048577 is out of range"},
		{"    media: {max_snapshot_mb: 193}\n", "workspace.surface.media.max_snapshot_mb: 193 is out of range"},
		{"    media: {svg: true}\n", `workspace.surface.media: unknown key "svg"`},
		{"    persist: {max_per_user: -1}\n", "workspace.surface.persist.max_per_user: -1 is out of range"},
		{"    persist: {idle_close_s: 7776001}\n", "workspace.surface.persist.idle_close_s: 7776001 is out of range"},
		{"    persist: {max_asset_mb: 257}\n", "workspace.surface.persist.max_asset_mb: 257 is out of range"},
		{"    persist: {max_starts_per_hour: 61}\n", "workspace.surface.persist.max_starts_per_hour: 61 is out of range"},
		{"    persist: {forever: true}\n", `workspace.surface.persist: unknown key "forever"`},
		{"    sharing: {max_members: -1}\n", "workspace.surface.sharing.max_members: -1 is out of range"},
		{"    sharing: {max_members: 1001}\n", "workspace.surface.sharing.max_members: 1001 is out of range"},
		{"    sharing: {max_member_ttl_s: 7776001}\n", "workspace.surface.sharing.max_member_ttl_s: 7776001 is out of range"},
		{"    sharing: {max_events_per_member_per_minute: -5}\n", "max_events_per_member_per_minute: -5 is out of range"},
		{"    sharing: {max_wakes_per_member_per_minute: 6001}\n", "max_wakes_per_member_per_minute: 6001 is out of range"},
		{"    sharing: {max_connections_per_member: 1025}\n", "max_connections_per_member: 1025 is out of range"},
		{"    sharing: {co_owners: true}\n", `workspace.surface.sharing: unknown key "co_owners"`},
	})
}

// Sounds are on with media unless written off, and off without it.
func TestWorkspaceSurfaceMedia_SoundsFollowEnabled(t *testing.T) {
	for block, want := range map[string]bool{
		"enabled: true": true, "enabled: false": false, "enabled: true\n      sounds: false": false, "sounds: true": false,
	} {
		cfg := mustLoadOn(t, surfaceYAML, "    media:\n      "+block+"\n")
		if got := cfg.Workspace.Resolved().Surface.Media.SoundsOn(); got != want {
			t.Errorf("%q: sounds on = %v, want %v", block, got, want)
		}
	}
}

// mapTilesBlock is a workspace block with one operator route, osm, and
// surface.map_tiles written as tiles.
func mapTilesBlock(tiles string) string {
	return "workspace:\n  egress:\n    routes:\n      osm: {url: \"https://tile.example.org/\"}\n" +
		"  surface:\n    enabled: true\n    map_tiles:\n" + tiles
}

// Absent, a surface serves no tiles; written, the unset keys take their
// defaults.
func TestWorkspaceSurfaceMapTiles_ResolvesTheDefaults(t *testing.T) {
	cfg := mustLoadOn(t, transcriptionBase, "")
	if got := cfg.Workspace.Resolved().Surface.MapTiles; got != nil {
		t.Fatalf("absent map_tiles resolved to %+v", got)
	}
	cfg = mustLoadOn(t, transcriptionBase, mapTilesBlock("      route: osm\n      attribution: \"© OpenStreetMap contributors\"\n"))
	got := cfg.Workspace.Resolved().Surface.MapTiles
	want := WorkspaceSurfaceMapTiles{Route: "osm", Path: "{z}/{x}/{y}.png", Attribution: "© OpenStreetMap contributors",
		MaxZoom: 19, CacheTTLS: 86400, CacheMaxBytes: 64 << 20}
	if got == nil || *got != want {
		t.Fatalf("resolved = %+v, want %+v", got, want)
	}
	if cfg.Workspace.Surface.MapTiles.Path != "" {
		t.Fatal("resolving wrote the defaults into the loaded config")
	}
}

func TestWorkspaceSurfaceMapTiles_RefusesWhatTheCoreCannotServe(t *testing.T) {
	const attr = "      attribution: x\n"
	refuseTexts(t, transcriptionBase+mapTilesBlock(""), [][2]string{
		{"      route: nope\n" + attr, `workspace.surface.map_tiles.route: "nope" is not an operator route`},
		{"      route: Bad_Name\n" + attr, `workspace.surface.map_tiles.route: "Bad_Name" is not a route name`},
		{"      route: osm\n", "workspace.surface.map_tiles.attribution: the provider's attribution is required"},
		{"      route: osm\n      attribution: \"   \"\n", "workspace.surface.map_tiles.attribution: the provider's attribution is required"},
		{"      route: osm\n" + attr + "      path: \"{z}/{x}.png\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      path: \"{z}/{x}/{y}/{z}.png\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      path: \"/{z}/{x}/{y}.png\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      path: \"../{z}/{x}/{y}.png\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      path: \"{z}/{x}/{y}.png#{s}\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      path: \"{z}/{x}/{y}{r}.png\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      max_zoom: 23\n", "workspace.surface.map_tiles.max_zoom: 23 is out of range"},
		{"      route: osm\n" + attr + "      cache_ttl_s: -1\n", "workspace.surface.map_tiles.cache_ttl_s: -1 is out of range"},
		{"      route: osm\n" + attr + "      cache_max_bytes: 1000\n", "workspace.surface.map_tiles.cache_max_bytes: 1000 is out of range"},
		{"      route: osm\n" + attr + "      provider: osm\n", `unknown key "provider"`},
	})
	// A path with a query (a style, a scale) is a path.
	mustLoadOn(t, transcriptionBase, mapTilesBlock("      route: osm\n"+attr+"      path: \"styles/{z}/{x}/{y}@2x.png?lang=uk\"\n"))
}
