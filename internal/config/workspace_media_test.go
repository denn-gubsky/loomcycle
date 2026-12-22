package config

import (
	"strings"
	"testing"
)

// resolvedMedia is workspace.surface.media absent, resolved: off, at the
// RFC IR defaults.
var resolvedMedia = WorkspaceSurfaceMedia{MaxPictureMB: 8, MaxVideoMB: 100, MaxAudioMB: 32, MaxSoundKB: 512, MaxSoundS: 10, MaxTenantMB: 2048, MaxSnapshotMB: 128}

// Absent, workspace.surface.media resolves off, at the RFC IR defaults.
func TestWorkspaceSurfaceMedia_AbsentResolvesOffAtTheDefaults(t *testing.T) {
	cfg, err := loadConversion(t, "workspace:\n  surface:\n    enabled: true\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Workspace.Resolved().Surface.Media; got != resolvedMedia {
		t.Fatalf("resolved = %+v, want %+v", got, resolvedMedia)
	}
}

// Written, the media block keeps what it says and its unset keys take the
// defaults; resolving never writes into the loaded config.
func TestWorkspaceSurfaceMedia_KeepsWhatIsWrittenAndDefaultsTheRest(t *testing.T) {
	cfg, err := loadConversion(t, "workspace:\n  surface:\n    enabled: true\n    media:\n      enabled: true\n      video: true\n      max_picture_mb: 64\n      max_sound_s: 60\n      max_tenant_mb: 100\n")
	if err != nil {
		t.Fatal(err)
	}
	want := WorkspaceSurfaceMedia{Enabled: true, Video: true, MaxPictureMB: 64, MaxVideoMB: 100, MaxAudioMB: 32, MaxSoundKB: 512, MaxSoundS: 60, MaxTenantMB: 100, MaxSnapshotMB: 128}
	if got := cfg.Workspace.Resolved().Surface.Media; got != want {
		t.Fatalf("resolved = %+v, want %+v", got, want)
	}
	if cfg.Workspace.Surface.Media.MaxAudioMB != 0 {
		t.Fatal("resolving wrote the defaults into the loaded config")
	}
}

func TestWorkspaceSurfaceMedia_RefusesOutOfRangeAndUnknownKeys(t *testing.T) {
	for _, c := range []struct{ block, want string }{
		{"      max_picture_mb: 65\n", "workspace.surface.media.max_picture_mb: 65 is out of range"},
		{"      max_picture_mb: -1\n", "workspace.surface.media.max_picture_mb: -1 is out of range"},
		{"      max_video_mb: 2049\n", "workspace.surface.media.max_video_mb: 2049 is out of range"},
		{"      max_audio_mb: 513\n", "workspace.surface.media.max_audio_mb: 513 is out of range"},
		{"      max_sound_kb: 4097\n", "workspace.surface.media.max_sound_kb: 4097 is out of range"},
		{"      max_sound_s: 61\n", "workspace.surface.media.max_sound_s: 61 is out of range"},
		{"      max_tenant_mb: 1048577\n", "workspace.surface.media.max_tenant_mb: 1048577 is out of range"},
		{"      max_snapshot_mb: 193\n", "workspace.surface.media.max_snapshot_mb: 193 is out of range"},
		{"      svg: true\n", `workspace.surface.media: unknown key "svg"`},
	} {
		_, err := loadConversion(t, "workspace:\n  surface:\n    enabled: true\n    media:\n      enabled: true\n"+c.block)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want %q", c.block, err, c.want)
		}
	}
}

// Sounds are on with media unless written off, and off without it.
func TestWorkspaceSurfaceMedia_SoundsFollowEnabled(t *testing.T) {
	for block, want := range map[string]bool{
		"enabled: true": true, "enabled: false": false, "enabled: true\n      sounds: false": false, "sounds: true": false,
	} {
		cfg, err := loadConversion(t, "workspace:\n  surface:\n    enabled: true\n    media:\n      "+block+"\n")
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Workspace.Resolved().Surface.Media.SoundsOn(); got != want {
			t.Errorf("%q: sounds on = %v, want %v", block, got, want)
		}
	}
}
