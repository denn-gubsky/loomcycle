package docversion

import (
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
// loomboard are versioned on their own and are not matched.
var ownImage = regexp.MustCompile(`denngubsky/loomcycle(?:-browser|-worker|-ws-worker|-workspace-browser|-workspace)?:(?:\$\{[A-Za-z_]+:-)?(\d+)\.(\d+)\.\d+`)

// TestComposeVersionDrift_OwnImagesNameTheCurrentMinorOrTheOneBefore: a compose
// a person pastes from the repo must not pin a runtime that is many releases
// old (the TrueNAS and cloud files named 1.153.0 at 1.177.0, so a copy of them
// missed every fix since, and 1.153.0 has no docker filter role to run). A tag
// may be the newest tag's minor or the one before; the one after is allowed for
// the window between a release's notes merge and its tag, as in
// TestDocVersionDrift_EachCurrentVersionIsTheNewestTag. The release's notes
// pull request moves the tags.
func TestComposeVersionDrift_OwnImagesNameTheCurrentMinorOrTheOneBefore(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	latest := os.Getenv("LOOMCYCLE_LATEST_TAG")
	if latest == "" {
		latest = newestLocalTag(root)
	}
	if latest == "" {
		t.Skip("no release tag: set LOOMCYCLE_LATEST_TAG or fetch tags")
	}
	tagMajor, tagMinor, ok := majorMinor(strings.TrimPrefix(latest, "v"))
	if !ok {
		t.Fatalf("newest tag %q is not vMAJOR.MINOR.PATCH", latest)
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
			if major != tagMajor || minor < tagMinor-1 || minor > tagMinor+1 {
				t.Errorf("%s: %q names %d.%d; the newest tag is %s — move it to %d.%d.0 (a release's notes pull request moves these)",
					rel(root, f), m[0], major, minor, latest, tagMajor, tagMinor)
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
				major, minor, ok := majorMinor(img.Tag)
				if !ok || major != tagMajor || minor < tagMinor-1 || minor > tagMinor+1 {
					t.Errorf("%s: images.%s.tag %q; the newest tag is %s", rel(root, f), name, img.Tag, latest)
				}
			}
		}
	}
	if seen < 8 {
		t.Fatalf("saw only %d own-image tags: the pattern no longer matches the files", seen)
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
