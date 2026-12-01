package workflowcheck

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type raceShard struct {
	Shard   string `json:"shard"`
	Within  string `json:"within"`
	Without string `json:"without"`
	Split   string `json:"split"`
}

// TestRaceMatrix_EveryPackageRunsOnce: in each layout scripts/ci/race-matrix.sh
// prints, the last shard runs ./... without exactly the packages the other
// shards name, so no package is skipped or run twice, and a package split by
// test name is split into parts 1..N with no part missing.
func TestRaceMatrix_EveryPackageRunsOnce(t *testing.T) {
	for _, env := range []string{"github-hosted", "self-hosted"} {
		t.Run(env, func(t *testing.T) {
			out, err := exec.Command("bash", filepath.Join("..", "race-matrix.sh"), env).Output()
			if err != nil {
				t.Fatalf("race-matrix.sh %s: %v", env, err)
			}
			var m struct {
				Include []raceShard `json:"include"`
			}
			if err := json.Unmarshal(out, &m); err != nil {
				t.Fatalf("not JSON: %v\n%s", err, out)
			}
			if len(m.Include) < 2 {
				t.Fatalf("want at least two shards, got %d", len(m.Include))
			}
			last := m.Include[len(m.Include)-1]
			if last.Within != "./..." {
				t.Fatalf("last shard %q must run ./..., runs %q", last.Shard, last.Within)
			}
			named := map[string]bool{}
			parts := map[string][]string{}
			for _, s := range m.Include[:len(m.Include)-1] {
				if s.Without != "" || s.Within == "./..." {
					t.Errorf("shard %q: only the last shard may run ./... or exclude packages", s.Shard)
				}
				for _, p := range strings.Fields(s.Within) {
					if s.Split == "" && named[p] {
						t.Errorf("package %s is named by two shards", p)
					}
					named[p] = true
					if s.Split != "" {
						parts[p] = append(parts[p], s.Split)
					}
				}
			}
			without := strings.Fields(last.Without)
			for p := range named {
				if !slices.Contains(without, p) {
					t.Errorf("%s runs in its own shard and again in %q", p, last.Shard)
				}
			}
			for _, p := range without {
				if !named[p] {
					t.Errorf("%q excludes %s, which no other shard runs", last.Shard, p)
				}
			}
			for p, got := range parts {
				n := len(got)
				var want []string
				for i := 1; i <= n; i++ {
					want = append(want, fmt.Sprintf("%d/%d", i, n))
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("%s is split as %v; want parts %v", p, got, want)
				}
			}
		})
	}
}
