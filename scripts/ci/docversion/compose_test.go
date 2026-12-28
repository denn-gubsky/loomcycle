package docversion

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// shippedComposeFiles are the compose files and catalog values a person copies
// from the repo. Found by name, so a new one is checked without editing this
// test.
func shippedComposeFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		n := d.Name()
		compose := (strings.HasPrefix(n, "docker-compose") || strings.HasPrefix(n, "compose.")) &&
			(strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml"))
		if compose || n == "ix_values.yaml" {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	if len(out) < 8 {
		t.Fatalf("found only %d compose files under %s: the walk is broken", len(out), root)
	}
	return out
}

// ownImage matches loomcycle's own images, in a compose line or a comment, with
// the tag as a literal or as the default of a `${VAR:-tag}`. The bridges and
// loomboard are versioned on their own: bridgeImage covers the bridges,
// loomboard (another repository's release) is not matched.
var ownImage = regexp.MustCompile(`denngubsky/loomcycle(?:-browser|-worker|-ws-worker|-workspace-browser|-workspace)?:(?:\$\{[A-Za-z_]+:-)?(\d+)\.(\d+)\.\d+`)

// bridgeImage matches a platform bridge's image and its version, as ownImage
// does.
var bridgeImage = regexp.MustCompile(`denngubsky/loomcycle-bridge-([a-z]+):(?:\$\{[A-Za-z_]+:-)?(\d+\.\d+\.\d+)`)

// composeReference is the version the shipped compose files are checked
// against: LOOMCYCLE_LATEST_TAG when set (release.yml sets it to the tag it
// builds), else README.md's "(currently vX.Y)". README needs no tags, so the
// check runs on every pull request (ci.yml's census job), and the release-notes
// pull request, which moves README, fails until the compose tags move with it.
func composeReference(t *testing.T, root string) (name string, major, minor int) {
	t.Helper()
	if tag := os.Getenv("LOOMCYCLE_LATEST_TAG"); tag != "" {
		major, minor, ok := majorMinor(strings.TrimPrefix(tag, "v"))
		if !ok {
			t.Fatalf("LOOMCYCLE_LATEST_TAG %q is not vMAJOR.MINOR.PATCH", tag)
		}
		return tag, major, minor
	}
	raw, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	m := readmeCurrent.FindAllStringSubmatch(string(raw), -1)
	if len(m) != 1 {
		t.Fatalf("README.md: %d matches of %q, want exactly 1", len(m), readmeCurrent)
	}
	major, _ = strconv.Atoi(m[0][1])
	minor, _ = strconv.Atoi(m[0][2])
	return "README.md v" + m[0][1] + "." + m[0][2], major, minor
}

// readmeCurrent is README.md's claim in docversion_test.go's claims.
var readmeCurrent = regexp.MustCompile(`\(currently v(\d+)\.(\d+)\)`)

// TestComposeVersionDrift_OwnImagesNameTheCurrentMinorOrTheOneBefore: a compose
// a person pastes from the repo must not pin a runtime that is many releases
// old (the TrueNAS and cloud files named 1.153.0 at 1.177.0, so a copy of them
// missed every fix since, and 1.153.0 has no docker filter role to run; v1.180.0
// shipped them at 1.178.0). A tag may be the reference's minor or the one
// before it (composeReference). The release's notes pull request moves them.
func TestComposeVersionDrift_OwnImagesNameTheCurrentMinorOrTheOneBefore(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	ref, refMajor, refMinor := composeReference(t, root)
	ok := func(major, minor int) bool {
		return major == refMajor && minor >= refMinor-1 && minor <= refMinor
	}
	seen := 0
	for _, f := range shippedComposeFiles(t, root) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ownImage.FindAllStringSubmatch(string(raw), -1) {
			seen++
			major, _ := strconv.Atoi(m[1])
			minor, _ := strconv.Atoi(m[2])
			if !ok(major, minor) {
				t.Errorf("%s: %q names %d.%d; the reference is %s — move it to %d.%d.0 (a release's notes pull request moves these)",
					rel(root, f), m[0], major, minor, ref, refMajor, refMinor)
			}
		}
		// The catalog's values file names the image and its tag apart.
		if filepath.Base(f) == "ix_values.yaml" {
			var v struct {
				Images map[string]struct{ Repository, Tag string } `yaml:"images"`
			}
			if err := yaml.Unmarshal(raw, &v); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			for name, img := range v.Images {
				if !strings.HasPrefix(img.Repository, "denngubsky/loomcycle") {
					continue
				}
				seen++
				major, minor, valid := majorMinor(img.Tag)
				if !valid || !ok(major, minor) {
					t.Errorf("%s: images.%s.tag %q; the reference is %s", rel(root, f), name, img.Tag, ref)
				}
			}
		}
	}
	if seen < 8 {
		t.Fatalf("saw only %d own-image tags: the pattern no longer matches the files", seen)
	}
}

// TestComposeVersionDrift_BridgeImagesNameTheirPackageVersion: a bridge image
// in a shipped compose names its package's version (packages/bridge-<name>),
// so the patch releases reach a deployment that copies the file. The cloud
// compose defaulted the Telegram bridge to 0.5.0 three patch releases after
// it. A bridge release's pull request moves the compose with the package.
func TestComposeVersionDrift_BridgeImagesNameTheirPackageVersion(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	seen := 0
	for _, f := range shippedComposeFiles(t, root) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range bridgeImage.FindAllStringSubmatch(string(raw), -1) {
			seen++
			pkg := filepath.Join(root, "packages", "bridge-"+m[1], "package.json")
			b, err := os.ReadFile(pkg)
			if err != nil {
				t.Errorf("%s: %q names bridge %q, which has no %s", rel(root, f), m[0], m[1], rel(root, pkg))
				continue
			}
			var p struct {
				Version string `json:"version"`
			}
			if err := json.Unmarshal(b, &p); err != nil {
				t.Fatalf("%s: %v", rel(root, pkg), err)
			}
			if m[2] != p.Version {
				t.Errorf("%s: %q names %s; %s is at %s — move the compose to it",
					rel(root, f), m[0], m[2], rel(root, pkg), p.Version)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no bridge image in a shipped compose: the pattern no longer matches the files")
	}
}

// TestComposeSocket_OnlyADockerFilterMountsTheDockerSocket: the raw Docker
// socket is host root. A shipped compose gives it to the docker-filter service
// (RFC HJ) alone, which forwards only what one workspace worker's engine sends;
// the worker itself gets DOCKER_HOST.
func TestComposeSocket_OnlyADockerFilterMountsTheDockerSocket(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	mounts := 0
	for _, f := range shippedComposeFiles(t, root) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		// Live services, by structure.
		var doc struct {
			Services map[string]struct {
				Command any      `yaml:"command"`
				Volumes []any    `yaml:"volumes"`
				_       struct{} `yaml:"-"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			continue // a catalog template is not a compose file
		}
		for name, svc := range doc.Services {
			filter := strings.Contains(strings.ToLower(formatAny(svc.Command)), "docker-filter")
			for _, v := range svc.Volumes {
				if s, ok := v.(string); ok && strings.Contains(s, "docker.sock") {
					mounts++
					if !filter {
						t.Errorf("%s: service %q mounts the Docker socket and is not a docker-filter (command --role docker-filter)", rel(root, f), name)
					}
				}
			}
		}
		// Commented examples: any mention of a socket mount needs the filter
		// in the same file.
		if strings.Contains(string(raw), "/var/run/docker.sock:") && !strings.Contains(string(raw), "docker-filter") {
			t.Errorf("%s: a Docker socket mount (even in a comment) with no docker-filter service beside it", rel(root, f))
		}
	}
	if mounts == 0 {
		t.Fatal("no service mounts the socket: the check no longer reads the files")
	}
}

func rel(root, p string) string {
	if r, err := filepath.Rel(root, p); err == nil {
		return r
	}
	return p
}

func formatAny(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var b strings.Builder
		for _, e := range x {
			b.WriteString(formatAny(e))
			b.WriteByte(' ')
		}
		return b.String()
	}
	return ""
}

// guideImage matches an image line of a compose block in a guide, with its
// repository and its whole version.
var guideImage = regexp.MustCompile(`(?m)^\s*image:\s*(denngubsky/loomcycle[a-z-]*):(\d+\.\d+\.\d+)`)

// TestComposeVersionDrift_TheTrueNASGuideNamesTheComposeFilesImages: INSTALL.md
// repeats the paste composes, and the check above reads compose files only, so
// the guide stayed at 1.153.0 while they moved on. It runs here so the release's
// notes pull request, which moves the compose tags, sees it.
func TestComposeVersionDrift_TheTrueNASGuideNamesTheComposeFilesImages(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "deploy", "truenas")
	read := func(name string) [][]string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return guideImage.FindAllStringSubmatch(string(raw), -1)
	}
	shipped := map[string]string{}
	for _, f := range []string{"docker-compose.yaml", "docker-compose.browser.yaml"} {
		for _, m := range read(f) {
			shipped[m[1]] = m[2]
		}
	}
	guide := read("INSTALL.md")
	if len(shipped) < 3 || len(guide) < 3 {
		t.Fatalf("found %d compose images and %d guide image lines: the pattern no longer matches", len(shipped), len(guide))
	}
	for _, m := range guide {
		if want := shipped[m[1]]; m[2] != want {
			t.Errorf("deploy/truenas/INSTALL.md: %s:%s; the compose files pin %q", m[1], m[2], want)
		}
	}
}
