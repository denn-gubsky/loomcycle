package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const volTestPreamble = `defaults: { provider: anthropic, model: claude-sonnet-4-6 }
`

func writeVolConfig(t *testing.T, body string) string {
	t.Helper()
	tmp := t.TempDir()
	yamlPath := filepath.Join(tmp, "c.yaml")
	if err := os.WriteFile(yamlPath, []byte(volTestPreamble+body), 0o600); err != nil {
		t.Fatal(err)
	}
	return yamlPath
}

// A volumes entry whose path does not exist is a config-load error (static
// volumes map existing infrastructure; the runtime never creates them).
func TestLoadVolumes_MissingPathErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	yamlPath := writeVolConfig(t, `
volumes:
  work: { path: `+missing+`, mode: rw }
agents:
  a: { model: claude-sonnet-4-6 }
`)
	_, err := Load(yamlPath)
	if err == nil || !strings.Contains(err.Error(), "must already exist") {
		t.Fatalf("expected missing-path error, got %v", err)
	}
}

// A volumes entry pointing at a file (not a directory) is a config-load error.
func TestLoadVolumes_NonDirPathErrors(t *testing.T) {
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	yamlPath := writeVolConfig(t, `
volumes:
  work: { path: `+f+`, mode: rw }
agents:
  a: { model: claude-sonnet-4-6 }
`)
	_, err := Load(yamlPath)
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected not-a-directory error, got %v", err)
	}
}

// Two volumes marked default:true is a config-load error.
func TestLoadVolumes_TwoDefaultsErrors(t *testing.T) {
	d := t.TempDir()
	yamlPath := writeVolConfig(t, `
volumes:
  a: { path: `+d+`, mode: rw, default: true }
  b: { path: `+d+`, mode: ro, default: true }
agents:
  ag: { model: claude-sonnet-4-6 }
`)
	_, err := Load(yamlPath)
	if err == nil || !strings.Contains(err.Error(), "at most one volume may be default") {
		t.Fatalf("expected two-defaults error, got %v", err)
	}
}

// An agent binding to a volume not declared in the top-level map errors.
func TestLoadVolumes_AgentBindsUndeclaredErrors(t *testing.T) {
	d := t.TempDir()
	yamlPath := writeVolConfig(t, `
volumes:
  work: { path: `+d+`, mode: rw, default: true }
agents:
  a:
    model: claude-sonnet-4-6
    volumes: [nonesuch]
`)
	_, err := Load(yamlPath)
	if err == nil || !strings.Contains(err.Error(), "unknown volume") {
		t.Fatalf("expected unknown-volume binding error, got %v", err)
	}
}

// An agent binding only to DECLARED volumes loads cleanly and the absolute
// path is normalised in place.
func TestLoadVolumes_AgentBindsDeclaredLoads(t *testing.T) {
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	yamlPath := writeVolConfig(t, `
volumes:
  work: { path: `+d+`, mode: rw, default: true }
  ref:  { path: `+d+`, mode: ro }
agents:
  a:
    model: claude-sonnet-4-6
    volumes: [work, ref]
`)
	cfg, err := Load(yamlPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Volumes["work"].Path; got != d {
		t.Errorf("volume path = %q, want absolute %q", got, d)
	}
	if cfg.Volumes["ref"].Mode != "ro" {
		t.Errorf("ref volume should be ro; got %q", cfg.Volumes["ref"].Mode)
	}
}

// The legacy jail env vars are retired, and setting one stops the load with a
// pointer at `volumes:`: a deploy that relied on the jail would otherwise come
// up with its agents' file access decided by something it never wrote.
func TestLoad_LegacyJailEnvStopsTheLoad(t *testing.T) {
	yamlPath := writeVolConfig(t, `
agents:
  a: { model: claude-sonnet-4-6 }
`)
	for _, name := range []string{"LOOMCYCLE_READ_ROOT", "LOOMCYCLE_WRITE_ROOT", "LOOMCYCLE_BASH_CWD"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "/work/sandbox")
			_, err := Load(yamlPath)
			if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "volumes:") {
				t.Fatalf("Load: err = %v, want a refusal naming %s and pointing at `volumes:`", err, name)
			}
		})
	}
}

// An explicit `default` volume in yaml loads and is honored verbatim (path /
// mode / default flag); unbound agents bind to it.
func TestLoadVolumes_ExplicitDefaultLoads(t *testing.T) {
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	yamlPath := writeVolConfig(t, `
volumes:
  default: { path: `+d+`, mode: ro, default: true }
agents:
  a: { model: claude-sonnet-4-6 }
`)
	cfg, err := Load(yamlPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	v := cfg.Volumes["default"]
	if v.Path != d || !v.ReadOnly() || !v.Default {
		t.Errorf("explicit default = %+v, want {path:%q, ro, default:true}", v, d)
	}
}

// An unknown mode (not ro / rw / "") is a config-load error.
func TestLoadVolumes_InvalidModeErrors(t *testing.T) {
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	yamlPath := writeVolConfig(t, `
volumes:
  data: { path: `+d+`, mode: readwrite }
agents:
  a: { model: claude-sonnet-4-6 }
`)
	if _, err := Load(yamlPath); err == nil {
		t.Fatal("an invalid volume mode must be a config-load error")
	}
}

// RFC AH Phase 2a: two volumes marked dynamic_root:true is a config-load
// error — there can be exactly one operator-blessed parent the VolumeDef
// substrate provisions dynamic volumes inside.
func TestLoadVolumes_TwoDynamicRootsErrors(t *testing.T) {
	d := t.TempDir()
	yamlPath := writeVolConfig(t, `
volumes:
  pool-a: { path: `+d+`, mode: rw, dynamic_root: true }
  pool-b: { path: `+d+`, mode: rw, dynamic_root: true }
agents:
  ag: { model: claude-sonnet-4-6 }
`)
	_, err := Load(yamlPath)
	if err == nil || !strings.Contains(err.Error(), "at most one volume may be dynamic_root") {
		t.Fatalf("expected two-dynamic-roots error, got %v", err)
	}
}

// A single dynamic_root:true volume loads + carries the flag through.
func TestLoadVolumes_DynamicRootLoads(t *testing.T) {
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	yamlPath := writeVolConfig(t, `
volumes:
  pool: { path: `+d+`, mode: rw, dynamic_root: true }
agents:
  a: { model: claude-sonnet-4-6 }
`)
	cfg, err := Load(yamlPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Volumes["pool"].DynamicRoot {
		t.Errorf("dynamic_root flag dropped: %+v", cfg.Volumes["pool"])
	}
}

// An invalid volume_def_scopes entry (not "any" / "named:<x>") errors.
func TestLoadVolumes_InvalidVolumeDefScopeErrors(t *testing.T) {
	d := t.TempDir()
	yamlPath := writeVolConfig(t, `
volumes:
  pool: { path: `+d+`, mode: rw, dynamic_root: true }
agents:
  a: { model: claude-sonnet-4-6, volume_def_scopes: [self] }
`)
	_, err := Load(yamlPath)
	if err == nil || !strings.Contains(err.Error(), "volume_def_scopes") {
		t.Fatalf("expected volume_def_scopes validation error, got %v", err)
	}
}

// An invalid design_def_scopes entry (not "any" / "named:<x>") errors (RFC
// HM Amendment 4 §A4.9); the two shapes load.
func TestLoadAgents_DesignDefScopesHoldsToItsClosedSet(t *testing.T) {
	for _, bad := range []string{"[self]", "[descendants]", `["named:"]`} {
		_, err := Load(writeVolConfig(t, "agents:\n  a: { model: claude-sonnet-4-6, design_def_scopes: "+bad+" }\n"))
		if err == nil || !strings.Contains(err.Error(), "design_def_scopes") {
			t.Errorf("%s: %v, want a design_def_scopes error", bad, err)
		}
	}
	cfg, err := Load(writeVolConfig(t, "agents:\n  a: { model: claude-sonnet-4-6, design_def_scopes: [any, named:acme] }\n"))
	if err != nil {
		t.Fatalf("a valid grant: %v", err)
	}
	if got := cfg.Agents["a"].DesignDefScopes; len(got) != 2 || got[1] != "named:acme" {
		t.Errorf("loaded %v", got)
	}
}

// RFC HS D5: downloads opens a static volume to the download route; it is
// off by default.
func TestLoadVolumes_DownloadsLoadsAndIsOffByDefault(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pool, docs, work := filepath.Join(root, "pool"), filepath.Join(root, "docs"), filepath.Join(root, "work")
	for _, d := range []string{pool, docs, work} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := Load(writeVolConfig(t, `
volumes:
  pool: { path: `+pool+`, mode: rw, dynamic_root: true }
  docs: { path: `+docs+`, mode: rw, downloads: true }
  work: { path: `+work+`, mode: rw }
agents:
  a: { model: claude-sonnet-4-6 }
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Volumes["docs"].Downloads || cfg.Volumes["work"].Downloads || cfg.Volumes["pool"].Downloads {
		t.Fatalf("downloads = docs %v work %v pool %v, want only docs", cfg.Volumes["docs"].Downloads, cfg.Volumes["work"].Downloads, cfg.Volumes["pool"].Downloads)
	}
}

// downloads is refused where it would serve the dynamic root's tree: on the
// dynamic root itself, or on a volume at or above it, symlinks resolved.
func TestLoadVolumes_DownloadsRefusedOnTheDynamicRootsTree(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pool := filepath.Join(root, "pool")
	if err := os.Mkdir(pool, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "via-link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	for name, vols := range map[string]string{
		"on the dynamic root": "  pool: { path: " + pool + ", mode: rw, dynamic_root: true, downloads: true }",
		"above it":            "  pool: { path: " + pool + ", mode: rw, dynamic_root: true }\n  all: { path: " + root + ", mode: ro, downloads: true }",
		"through a symlink":   "  pool: { path: " + pool + ", mode: rw, dynamic_root: true }\n  all: { path: " + link + ", mode: ro, downloads: true }",
	} {
		_, err := Load(writeVolConfig(t, "volumes:\n"+vols+"\nagents:\n  a: { model: claude-sonnet-4-6 }\n"))
		if err == nil || !strings.Contains(err.Error(), "downloads: true cannot be set") {
			t.Errorf("%s: err = %v, want a downloads refusal", name, err)
		}
	}
}
