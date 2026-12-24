package workflowcheck

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestGoRaceShards_RunEveryPackageOnce: the go-race shards name their
// packages by hand, so a part left out of a split, or a package missing from
// the last shard's exclusions, would lose tests or run them twice with every
// job green.
func TestGoRaceShards_RunEveryPackageOnce(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Include []struct {
						Shard, Within, Without, Split string
					}
				}
			}
		}
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	var named, excluded []string // patterns the shards name, and the last one leaves out
	parts := map[string][]string{}
	rest := 0
	for _, s := range wf.Jobs["go-race"].Strategy.Matrix.Include {
		within := strings.Fields(s.Within)
		switch {
		case s.Within == "./...":
			rest++
			excluded = strings.Fields(s.Without)
		case s.Without != "":
			t.Errorf("shard %q: only the ./... shard may exclude packages", s.Shard)
		case s.Split != "":
			// split-tests.sh takes one package.
			if len(within) != 1 || strings.Contains(s.Within, "...") {
				t.Errorf("shard %q splits %q; a split shard names one package", s.Shard, s.Within)
				continue
			}
			if len(parts[s.Within]) == 0 {
				named = append(named, s.Within)
			}
			parts[s.Within] = append(parts[s.Within], s.Split)
		default:
			named = append(named, within...)
		}
	}
	if rest != 1 {
		t.Fatalf("%d shards run ./...; want one", rest)
	}
	for pkg, got := range parts {
		_, n, _ := strings.Cut(got[0], "/")
		count, err := strconv.Atoi(n)
		if err != nil {
			t.Fatalf("%s: split %q", pkg, got[0])
		}
		var want []string
		for i := 1; i <= count; i++ {
			want = append(want, fmt.Sprintf("%d/%d", i, count))
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s runs in parts %v; want %v", pkg, got, want)
		}
	}
	slices.Sort(named)
	slices.Sort(excluded)
	if !slices.Equal(named, excluded) {
		t.Errorf("the ./... shard excludes\n  %v\nand the other shards name\n  %v\nThey must be the same patterns, each once", excluded, named)
	}
	for i, a := range named {
		for _, b := range named[i+1:] {
			// One pattern inside another is one package in two shards.
			if a == b || covers(a, b) || covers(b, a) {
				t.Errorf("patterns %q and %q name the same package", a, b)
			}
		}
	}
}

// covers reports whether pattern a, ending in "/...", includes b.
func covers(a, b string) bool {
	root, ok := strings.CutSuffix(a, "...")
	return ok && strings.HasPrefix(b, root)
}
