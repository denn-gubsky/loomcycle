//go:build !race

// Not under the race detector: each is one goroutine reading the source of the
// whole repository. CI runs them plain (scripts/ci/race-excluded-tests.sh).

package archtest

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestProcessStarters_BuildTheChildEnvironmentThroughHostenv holds that every
// file under internal/ or cmd/ that makes a process builds the child's
// environment through internal/hostenv, unless processEnvExempt names the
// file with its reason. A child that inherits the core's environment gets its
// provider keys, its bearer, its database DSN and its master key.
func TestProcessStarters_BuildTheChildEnvironmentThroughHostenv(t *testing.T) {
	root := moduleRoot(t)
	mods := inTreeModules(t, root)
	rootPath := mods[0].Path
	starting := map[string]bool{}
	scrubbing := map[string]bool{}
	for _, p := range listForProcesses(t, root, mods) {
		if !underCoreTree(p.path) {
			continue
		}
		for _, f := range p.files {
			file := p.path + "/" + f
			src, err := os.ReadFile(filepath.Join(p.dir, f))
			if err != nil {
				t.Fatal(err)
			}
			sites, err := processSites(p.path, file, src)
			if err != nil {
				t.Fatalf("parse %s: %v", file, err)
			}
			if len(sites) == 0 {
				continue
			}
			starting[file] = true
			if scrubbing[file], err = importsPackage(file, src, rootPath+"/"+hostenvPkg); err != nil {
				t.Fatalf("parse %s: %v", file, err)
			}
		}
	}
	for _, p := range checkProcessEnv(processEnvExempt, starting, scrubbing) {
		t.Error(p)
	}
}

// TestProcessStarters_ReportsAChildEnvironmentNotBuiltThroughHostenv shows
// the rule can fail, both ways.
func TestProcessStarters_ReportsAChildEnvironmentNotBuiltThroughHostenv(t *testing.T) {
	got := checkProcessEnv(
		map[string]string{"internal/b/b.go": "fixture", "internal/c/c.go": "fixture", "internal/d/d.go": "fixture"},
		map[string]bool{"internal/a/a.go": true, "internal/b/b.go": true, "internal/c/c.go": true, "internal/e/e.go": true},
		map[string]bool{"internal/c/c.go": true, "internal/e/e.go": true},
	)
	want := []string{
		"internal/a/a.go makes a process",
		"processEnvExempt lists internal/c/c.go, which now builds",
		"processEnvExempt lists internal/d/d.go, which no longer makes",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d problems, want %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	for i, w := range want {
		if !strings.Contains(got[i], w) {
			t.Errorf("problem %d = %q, want it to contain %q", i, got[i], w)
		}
	}

	ok, err := importsPackage("x.go", []byte("package x\n\nimport he \"example.com/m/internal/hostenv\"\n\nvar _ = he.Scrubbed\n"), "example.com/m/internal/hostenv")
	if err != nil || !ok {
		t.Errorf("a renamed hostenv import: %v, %v", ok, err)
	}
}

// checkProcessEnv returns, sorted, one problem per process-making file that
// neither imports hostenv nor is exempt, and one per stale exemption.
func checkProcessEnv(exempt map[string]string, starting, scrubbing map[string]bool) []string {
	var problems []string
	for file := range starting {
		if !scrubbing[file] && exempt[file] == "" {
			problems = append(problems, fmt.Sprintf(
				"%s makes a process without building its environment through %s: start from hostenv.Scrubbed and add what the child needs, or name the file in processEnvExempt with its reason", file, hostenvPkg))
		}
	}
	for file := range exempt {
		switch {
		case !starting[file]:
			problems = append(problems, fmt.Sprintf("processEnvExempt lists %s, which no longer makes a process: delete its entry (the list may only shrink)", file))
		case scrubbing[file]:
			problems = append(problems, fmt.Sprintf("processEnvExempt lists %s, which now builds its child's environment through %s: delete its entry", file, hostenvPkg))
		}
	}
	sort.Strings(problems)
	return problems
}

// importsPackage reports whether a file's source imports path, under any name.
func importsPackage(file string, src []byte, path string) (bool, error) {
	f, err := parser.ParseFile(token.NewFileSet(), file, src, parser.ImportsOnly)
	if err != nil {
		return false, err
	}
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == path {
			return true, nil
		}
	}
	return false, nil
}
