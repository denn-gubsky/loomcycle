package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// copyMark in a test's doc comment, with a reason after it, lets the test be a
// near copy of another.
const copyMark = "near-copy:"

// smallTest is the number of distinct shingles below which a test may be a
// copy: a few lines that hand a store to a shared contract look alike and have
// nothing left to share. Of the 752 tests added in the 90 merges before this
// check, 12 such ones and only 5 larger ones were near copies.
const smallTest = 60

// errCopies makes newcopies exit 1, apart from the failures that exit 2.
var errCopies = errors.New("new tests are near copies of others")

// newCopies refuses the tests the working tree adds since base that are near
// copies of another test of their directory. The copies already there stay
// allowed, so no list of them is kept: a test counts as added when base has no
// test of its name there and deletes none it could be, renamed or moved.
func newCopies(ctx context.Context, w io.Writer, base string, min float64) error {
	if min <= 0 || min > 1 {
		return fmt.Errorf("-min %v is not above 0 and at most 1", min)
	}
	out, err := command(ctx, ".", "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	root := filepath.FromSlash(strings.TrimSpace(string(out)))
	// Only the changed files can hold a test that came or went.
	changed := map[string]bool{}
	for _, args := range [][]string{
		{"diff", "--name-only", "--no-renames", "-z", "--end-of-options", base},
		{"ls-files", "--others", "--exclude-standard", "-z"},
	} {
		out, err := command(ctx, root, "git", append(args, "--", "*_test.go", ":!**/testdata/**")...)
		if err != nil {
			return err
		}
		for f := range strings.SplitSeq(string(out), "\x00") {
			if f != "" {
				changed[f] = true
			}
		}
	}
	before, after := map[string][]testBody{}, map[string][]testBody{}
	for f := range changed {
		dir, file := path.Dir(f), filepath.Join(root, filepath.FromSlash(f))
		old, err := command(ctx, root, "git", "ls-tree", "-z", "--name-only", "--end-of-options", base, f)
		if err != nil {
			return err
		}
		if len(old) > 0 {
			if old, err = command(ctx, root, "git", "cat-file", "blob", base+":"+f); err != nil {
				return err
			}
			tests, err := fileTests(file, old)
			if err != nil {
				return err
			}
			before[dir] = append(before[dir], tests...)
		}
		src, err := os.ReadFile(file) // #nosec G304 -- a path git printed
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		tests, err := fileTests(file, src)
		if err != nil {
			return err
		}
		after[dir] = append(after[dir], tests...)
	}
	added := map[string][]testBody{}
	var gone []testBody
	for dir := range after {
		if tests := without(after[dir], before[dir]); len(tests) > 0 {
			added[dir] = tests
		}
	}
	for dir := range before {
		gone = append(gone, without(before[dir], after[dir])...)
	}

	checked, refused := 0, 0
	for _, dir := range slices.Sorted(maps.Keys(added)) {
		tests, err := testBodies(filepath.Join(root, filepath.FromSlash(dir)))
		if err != nil {
			return err
		}
		for _, t := range added[dir] {
			checked++
			if len(t.shingles) < smallTest {
				continue
			}
			// One deleted test accounts for one added test.
			if i, alike := nearest(t, gone, func(testBody) bool { return true }); alike >= min {
				gone = slices.Delete(gone, i, i+1)
				continue
			}
			// One of t's own name is t, or its twin for another build tag.
			i, alike := nearest(t, tests, func(o testBody) bool { return o.name != t.name })
			if alike < min {
				continue
			}
			file, _ := filepath.Rel(root, t.pos.Filename)
			if t.copyReason != "" {
				fmt.Fprintf(w, "allowed: %s %s: %s\n", filepath.ToSlash(file), t.name, t.copyReason)
				continue
			}
			refused++
			other := tests[i]
			otherFile, _ := filepath.Rel(root, other.pos.Filename)
			fmt.Fprintf(w, "%s:%d: %s is %.0f%% alike to %s (%s:%d)\n", filepath.ToSlash(file), t.pos.Line, t.name,
				alike*100, other.name, filepath.ToSlash(otherFile), other.pos.Line)
		}
	}
	fmt.Fprintf(w, "%d added tests checked, %d refused\n", checked, refused)
	if refused == 0 {
		return nil
	}
	fmt.Fprintf(w, `
Make the new test a row of the other one's table, or move the steps they share
into a helper. If they must stay apart, say why in the new test's doc comment:
  // %s <reason>
`, copyMark)
	return errCopies
}

// without returns the tests of a whose names b does not have.
func without(a, b []testBody) []testBody {
	names := map[string]bool{}
	for _, t := range b {
		names[t.name] = true
	}
	return slices.DeleteFunc(slices.Clone(a), func(t testBody) bool { return names[t.name] })
}

// nearest returns the index of the test most like t for which ok holds, and how
// alike they are.
func nearest(t testBody, tests []testBody, ok func(testBody) bool) (int, float64) {
	best, alike := -1, 0.0
	for i, o := range tests {
		if s := similarity(t.shingles, o.shingles); s > alike && ok(o) {
			best, alike = i, s
		}
	}
	return best, alike
}

func copyReason(doc *ast.CommentGroup) string {
	if doc == nil {
		return ""
	}
	for line := range strings.Lines(doc.Text()) {
		if reason, ok := strings.CutPrefix(line, copyMark); ok {
			return strings.TrimSpace(reason)
		}
	}
	return ""
}
