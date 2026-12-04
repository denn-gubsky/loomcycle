package docversion

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// goreleaserDocker is the part of a .goreleaser.yaml `dockers` entry the
// build-context check reads.
type goreleaserDocker struct {
	ID         string   `yaml:"id"`
	Dockerfile string   `yaml:"dockerfile"`
	ExtraFiles []string `yaml:"extra_files"`
}

// copySources returns the context paths a Dockerfile's COPY and ADD lines
// read. A COPY --from=<stage> reads another stage, not the context, so it is
// left out; other flags (--chmod, --chown) are skipped. A line continued with
// a trailing backslash is joined first.
func copySources(dockerfile string) []string {
	var out []string
	joined := strings.ReplaceAll(dockerfile, "\\\n", " ")
	for _, line := range strings.Split(joined, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "COPY", "ADD":
		default:
			continue
		}
		args := fields[1:]
		fromStage := false
		var paths []string
		for _, a := range args {
			if strings.HasPrefix(a, "--") {
				if strings.HasPrefix(a, "--from=") {
					fromStage = true
				}
				continue
			}
			paths = append(paths, a)
		}
		if fromStage || len(paths) < 2 {
			continue
		}
		out = append(out, paths[:len(paths)-1]...) // the last one is the destination
	}
	return out
}

// TestGoreleaserDockers_EveryCopiedPathIsInTheBuildContext: goreleaser builds
// each image from a context holding only the binary and the entry's
// extra_files, so a Dockerfile COPY of any other repo path fails the release
// and nowhere else. v1.178.0's release failed this way: #3265 added
// `COPY internal/workspace/link/loomlink` to Dockerfile.workspace without
// listing it in the four workspace images' extra_files ("not found").
func TestGoreleaserDockers_EveryCopiedPathIsInTheBuildContext(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	raw, err := os.ReadFile(filepath.Join(root, ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Dockers []goreleaserDocker `yaml:"dockers"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Dockers) == 0 {
		t.Fatal(".goreleaser.yaml has no dockers entries; the check would pass vacuously")
	}
	for _, d := range cfg.Dockers {
		body, err := os.ReadFile(filepath.Join(root, d.Dockerfile))
		if err != nil {
			t.Fatalf("%s: %v", d.ID, err)
		}
		inContext := map[string]bool{"loomcycle": true} // the binary goreleaser puts in the context
		for _, f := range d.ExtraFiles {
			inContext[f] = true
		}
		for _, src := range copySources(string(body)) {
			if !inContext[src] {
				t.Errorf("%s: %s copies %q, which is not in its extra_files", d.ID, d.Dockerfile, src)
			}
		}
	}
}
