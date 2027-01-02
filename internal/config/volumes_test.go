package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// tempVolumeDir is a new directory with its symlinks resolved, as a loaded
// volume path is.
func tempVolumeDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Static volumes map existing infrastructure: the runtime never creates one, so
// a path that is missing or is a file fails the load. At most one is the
// default, and at most one is the dynamic root, the operator-blessed parent the
// VolumeDef substrate provisions volumes inside (RFC AH Phase 2a).
func TestLoadVolumes_Refusals(t *testing.T) {
	d := t.TempDir()
	file := filepath.Join(d, "afile")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	refuseEach(t, yamlDefaults, []refusal{
		{"a missing path", "volumes: { work: { path: " + filepath.Join(d, "does-not-exist") + ", mode: rw } }", says{"volumes.work", "must already exist"}},
		{"a file", "volumes: { work: { path: " + file + ", mode: rw } }", says{"volumes.work", "not a directory"}},
		{"an unknown mode", "volumes: { data: { path: " + d + ", mode: readwrite } }", says{`volumes.data: invalid mode "readwrite"`}},
		{"two defaults", "volumes: { a: { path: " + d + ", default: true }, b: { path: " + d + ", mode: ro, default: true } }", says{"at most one volume may be default"}},
		{"two dynamic roots", "volumes: { a: { path: " + d + ", dynamic_root: true }, b: { path: " + d + ", dynamic_root: true } }", says{"at most one volume may be dynamic_root"}},
		{"an agent bound to an undeclared volume", "volumes: { work: { path: " + d + ", default: true } }\nagents: { a: { model: m, volumes: [nonesuch] } }", says{`agent "a"`, "unknown volume", "nonesuch"}},
	})
}

// A declared volume loads as written, its path absolute; an explicit default
// is honoured verbatim, and downloads (RFC HS D5: the volume is open to the
// download route) is off unless set.
func TestLoadVolumes_LoadsAsWritten(t *testing.T) {
	root := tempVolumeDir(t)
	dir := map[string]string{}
	for _, name := range []string{"default", "pool", "docs"} {
		dir[name] = filepath.Join(root, name)
		if err := os.Mkdir(dir[name], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := mustLoadYAML(t, yamlDefaults+`
volumes:
  default: { path: `+dir["default"]+`, mode: ro, default: true }
  pool: { path: `+dir["pool"]+`, mode: rw, dynamic_root: true }
  docs: { path: `+dir["docs"]+`, mode: rw, downloads: true }
agents:
  a: { model: claude-sonnet-4-6, volumes: [default, docs] }
`)
	want := map[string]Volume{
		"default": {Path: dir["default"], Mode: "ro", Default: true},
		"pool":    {Path: dir["pool"], Mode: "rw", DynamicRoot: true},
		"docs":    {Path: dir["docs"], Mode: "rw", Downloads: true},
	}
	if !reflect.DeepEqual(cfg.Volumes, want) {
		t.Errorf("volumes = %+v, want %+v", cfg.Volumes, want)
	}
	if !cfg.Volumes["default"].ReadOnly() || cfg.Volumes["docs"].ReadOnly() {
		t.Error("mode ro must be read-only, and rw not")
	}
}

// downloads is refused where it would serve the dynamic root's tree: on the
// dynamic root itself, or on a volume at, above or inside it, symlinks resolved.
func TestLoadVolumes_DownloadsRefusedOnTheDynamicRootsTree(t *testing.T) {
	root := tempVolumeDir(t)
	pool, link := filepath.Join(root, "pool"), filepath.Join(t.TempDir(), "via-link")
	inside := filepath.Join(pool, "acme", "repo-a")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	const refused = "downloads: true cannot be set"
	refuseEach(t, yamlDefaults+"volumes:\n  pool: { path: "+pool+", mode: rw, dynamic_root: true", []refusal{
		{"on the dynamic root", ", downloads: true }", says{refused}},
		{"above it", " }\n  all: { path: " + root + ", mode: ro, downloads: true }", says{refused}},
		{"through a symlink", " }\n  all: { path: " + link + ", mode: ro, downloads: true }", says{refused}},
		// RFC JU 3: <dynamic_root>/<tenant>/<name> is one tenant's volume.
		{"inside it", " }\n  docs: { path: " + inside + ", mode: ro, downloads: true }", says{"volumes.docs", refused, `dynamic_root volume "pool"`, "move it out"}},
		{"inside it through a symlink", " }\n  docs: { path: " + filepath.Join(link, "pool", "acme", "repo-a") + ", mode: ro, downloads: true }", says{refused, "move it out"}},
	})
}

// Without downloads a static volume inside the dynamic root still loads: an
// operator may have mapped one on purpose (RFC JU D4). The boot says that every
// tenant shares it.
func TestLoadVolumes_StaticVolumeInsideTheDynamicRootWarns(t *testing.T) {
	root := tempVolumeDir(t)
	pool, beside := filepath.Join(root, "pool"), filepath.Join(root, "pool-2")
	inside := filepath.Join(pool, "acme", "repo-a")
	for _, d := range []string{inside, beside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := mustLoadYAML(t, yamlDefaults+`
volumes:
  pool: { path: `+pool+`, mode: rw, dynamic_root: true }
  docs: { path: `+inside+`, mode: ro }
  beside: { path: `+beside+`, mode: ro }
`)
	if !warned(cfg, `volumes.docs: path is inside the dynamic_root volume "pool"`) {
		t.Errorf("warnings = %q, want one naming docs", cfg.Warnings)
	}
	for _, name := range []string{"pool", "beside"} {
		if warned(cfg, "volumes."+name) {
			t.Errorf("warnings = %q, want none for %s", cfg.Warnings, name)
		}
	}
}

// The legacy jail env vars are retired, and setting one stops the load with a
// pointer at `volumes:`: a deploy that relied on the jail would otherwise come
// up with its agents' file access decided by something it never wrote.
func TestLoad_LegacyJailEnvStopsTheLoad(t *testing.T) {
	for _, name := range []string{"LOOMCYCLE_READ_ROOT", "LOOMCYCLE_WRITE_ROOT", "LOOMCYCLE_BASH_CWD"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "/work/sandbox")
			refuseYAML(t, yamlDefaults, name, "volumes:")
		})
	}
}

// volume_def_scopes and design_def_scopes (RFC HM Amendment 4 §A4.9) hold to
// "any" and "named:<name>"; a self or descendants scope has no meaning for
// either.
func TestLoadAgents_VolumeAndDesignDefScopesHoldToTheirClosedSet(t *testing.T) {
	const agent = yamlDefaults + "agents:\n  a:\n    model: claude-sonnet-4-6\n"
	a := mustLoadOn(t, agent, "    design_def_scopes: [any, named:acme]\n    volume_def_scopes: [any, named:repo]\n").Agents["a"]
	if !reflect.DeepEqual(a.DesignDefScopes, []string{"any", "named:acme"}) || !reflect.DeepEqual(a.VolumeDefScopes, []string{"any", "named:repo"}) {
		t.Errorf("loaded design %v, volume %v", a.DesignDefScopes, a.VolumeDefScopes)
	}
	refuseTexts(t, agent, [][2]string{
		{"    volume_def_scopes: [self]\n", `agent "a": volume_def_scopes[0]`},
		{"    design_def_scopes: [self]\n", `agent "a": design_def_scopes[0]`},
		{"    design_def_scopes: [descendants]\n", `agent "a": design_def_scopes[0]`},
		{"    design_def_scopes: [\"named:\"]\n", `"named:" requires a non-empty design name`},
	})
}
