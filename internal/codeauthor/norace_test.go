//go:build !race

// Not under the race detector: each is one goroutine reading the source of the
// whole repository. CI runs them plain (scripts/ci/race-excluded-tests.sh).

package codeauthor

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCensus_EveryWayCodeComesInIsGatedOrListed(t *testing.T) {
	root := filepath.Join("..", "..")
	compiled, fields := map[string]int{}, map[string]int{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, ".pb.go") {
				return err
			}
			src, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			for _, line := range strings.Split(string(src), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "//") {
					continue
				}
				if compiles.MatchString(line) {
					compiled[rel]++
				}
				if holdsCode.MatchString(line) {
					fields[rel]++
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	compare(t, "compiles a code body", compiled, compileSites)
	compare(t, "has a field holding a code body", fields, codeFields)
}
