//go:build !race

// Not under the race detector: each is one goroutine reading the source of the
// whole repository. CI runs them plain (scripts/ci/race-excluded-tests.sh).

package providers_test

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestOptionalInterfaces_ReachedOnlyThroughAs walks the module's non-test Go
// sources and fails on a type assertion (or type-switch case) to an optional
// provider interface or to a concrete driver type.
func TestOptionalInterfaces_ReachedOnlyThroughAs(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()
	var violations []string
	files := 0
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if censusSkipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			files++
			inProviders := filepath.ToSlash(filepath.Dir(rel)) == "internal/providers"
			imports := importsOf(f)
			for _, typ := range assertedTypes(f) {
				if msg := censusViolation(typ, rel, inProviders, imports); msg != "" {
					violations = append(violations, fmt.Sprintf("%s: %s", fset.Position(typ.Pos()), msg))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// A walk that found nothing to look at proves nothing.
	if files < 100 {
		t.Fatalf("the census parsed only %d files — it is not walking the module", files)
	}
	sort.Strings(violations)
	for _, v := range violations {
		t.Error(v)
	}
}

func TestEmbedderAssertions_AllClassified(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()
	found := map[string]string{}
	var violations []string
	files := 0
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if censusSkipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			files++
			for _, typ := range embedderAssertionsIn(f) {
				if embedderAssertions[rel] == typ {
					found[rel] = typ
					continue
				}
				violations = append(violations, fmt.Sprintf("%s asserts an embedder to %s. The server's embedder is wrapped twice (its provider's lane, then the health observer): an assertion sees only the outermost wrapper. Decide which layer implements %s, then list the assertion in embedderAssertions.", rel, typ, typ))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 100 {
		t.Fatalf("the census parsed only %d files — it is not walking the module", files)
	}
	sort.Strings(violations)
	for _, v := range violations {
		t.Error(v)
	}
	// The list must not outlive what it lists: a stale entry would let the same
	// assertion come back somewhere else in that file unexamined.
	for rel, typ := range embedderAssertions {
		if found[rel] != typ {
			t.Errorf("embedderAssertions lists %s → %s, which is no longer there", rel, typ)
		}
	}
}

// TestEmbedderWrappers_AllImplementEmbedQuery — every type that unwraps to an
// embedder forwards query mode itself.
func TestEmbedderWrappers_AllImplementEmbedQuery(t *testing.T) {
	missing, wrappers := embedderWrappersMissingEmbedQuery(t, repoRoot(t))
	// Today: lanegate.Embedder and providers.ObservedEmbedder. A count below that
	// means the walk stopped finding them, not that they are gone.
	if wrappers < 2 {
		t.Fatalf("the census found %d embedder wrappers, want at least 2 — it is not seeing them", wrappers)
	}
	for _, m := range missing {
		t.Errorf("%s unwraps to an embedder but declares no EmbedQuery: every query through it falls back to Embed. Implement EmbedQuery the way its Embed works (same lane / same bookkeeping), handing on via providers.EmbedQuery.", m)
	}
}
