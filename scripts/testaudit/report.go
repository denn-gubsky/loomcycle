package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// audit reports one package: how long each test takes, which catch nothing,
// and which mutants nothing catches.
func (a *auditor) audit(ctx context.Context, dir string) error {
	p, err := listPackage(ctx, dir)
	if err != nil {
		return err
	}
	ms, err := mutantsOf(p.Dir, p.GoFiles)
	if err != nil {
		return err
	}
	s, err := a.load(ctx, p.Dir)
	if err != nil {
		return err
	}
	chosen, bare, covered := a.pick(ms, s)
	outcomes, err := a.judge(ctx, s, chosen, 0)
	if err != nil {
		return err
	}

	fmt.Fprintf(a.out, "%s: %s, %.2fs in one run\n", p.ImportPath, plural(len(s.tests), "test"), s.total.Seconds())
	printLeftOut(a.out, "", s)
	fmt.Fprintf(a.out, "%s: %d on lines no test runs; %d of the %d others tried\n",
		plural(len(ms), "mutant"), len(bare), len(chosen), covered)

	catches, alone := map[string]int{}, map[string]int{}
	for _, o := range outcomes {
		for _, t := range o.by {
			catches[t]++
			if len(o.by) == 1 {
				alone[t]++
			}
		}
	}
	tests := slices.Clone(s.tests)
	slices.SortStableFunc(tests, func(x, y string) int { return cmp.Compare(s.took[y], s.took[x]) })
	fmt.Fprintf(a.out, "\nTests, slowest first (seconds, mutants caught, mutants only it caught)\n")
	for _, t := range tests {
		fmt.Fprintf(a.out, "  %7.2f %5d %5d  %s\n", s.took[t].Seconds(), catches[t], alone[t], t)
	}
	idle := slices.DeleteFunc(slices.Clone(s.tests), func(t string) bool { return catches[t] > 0 })
	fmt.Fprintf(a.out, "\nTests that catch no sampled mutant: %d (read each before deciding: the mutants model few kinds of mistake)\n", len(idle))
	for _, t := range idle {
		fmt.Fprintf(a.out, "  %s\n", t)
	}
	only := func(v verdict) (list []outcome) {
		for _, o := range outcomes {
			if o.verdict == v {
				list = append(list, o)
			}
		}
		return list
	}
	printOutcomes(a.out, "Mutants the tests run but do not catch", only(survived))
	var bareOutcomes []outcome
	for _, m := range bare {
		bareOutcomes = append(bareOutcomes, outcome{mutant: m})
	}
	printOutcomes(a.out, "Mutants on lines no test runs", bareOutcomes)
	printOutcomes(a.out, "Mutants that failed a test once and then not again (flaky)", only(unstable))
	fmt.Fprintf(a.out, "\n%d caught, %d not caught, %d unstable, %d did not compile\n",
		len(only(caught)), len(only(survived)), len(only(unstable)), len(only(noBuild)))
	return nil
}

// compare reports whether the tests in dir catch every mutant that the tests
// of the same package caught in the tree named by before.
func (a *auditor) compare(ctx context.Context, before, dir string) (err error) {
	newPkg, err := listPackage(ctx, dir)
	if err != nil {
		return err
	}
	root, rel, err := locate(ctx, newPkg.Dir)
	if err != nil {
		return err
	}
	oldRoot, remove, err := a.openTree(ctx, root, before)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, remove()) }()
	if oldRoot == root {
		return fmt.Errorf("-before %s is the tree the new tests are in", before)
	}
	if _, err := os.Stat(filepath.Join(oldRoot, rel)); err != nil {
		return fmt.Errorf("-before %s has no such package: %w", before, err)
	}
	oldPkg, err := listPackage(ctx, filepath.Join(oldRoot, rel))
	if err != nil {
		return err
	}
	if diff, err := productDiff(oldPkg, newPkg); err != nil {
		return err
	} else if len(diff) > 0 {
		return fmt.Errorf("the product code of %s differs between the two trees (%s), so their tests cannot be compared; give -before the merge base, or compare before changing the code",
			newPkg.ImportPath, strings.Join(diff, ", "))
	}

	ms, err := mutantsOf(newPkg.Dir, newPkg.GoFiles)
	if err != nil {
		return err
	}
	oldSuite, err := a.load(ctx, oldPkg.Dir)
	if err != nil {
		return err
	}
	newSuite, err := a.load(ctx, newPkg.Dir)
	if err != nil {
		return err
	}
	chosen, bare, covered := a.pick(ms, oldSuite, newSuite)
	if len(chosen) == 0 {
		return errors.New("no test on either side runs a line with a mutant, so there is nothing to compare")
	}
	oldOutcomes, err := a.judge(ctx, oldSuite, chosen, 1)
	if err != nil {
		return err
	}
	newOutcomes, err := a.judge(ctx, newSuite, chosen, 1)
	if err != nil {
		return err
	}

	c := compareOutcomes(oldOutcomes, newOutcomes)
	fmt.Fprintf(a.out, "%s, before (%s) and after\n", newPkg.ImportPath, before)
	fmt.Fprintf(a.out, "  tests           %6d %6d\n", len(oldSuite.tests), len(newSuite.tests))
	fmt.Fprintf(a.out, "  seconds, 1 run  %6.2f %6.2f\n", oldSuite.total.Seconds(), newSuite.total.Seconds())
	fmt.Fprintf(a.out, "  mutants caught  %6d %6d\n", c.before, c.after)
	printLeftOut(a.out, "before: ", oldSuite)
	printLeftOut(a.out, "after: ", newSuite)
	fmt.Fprintf(a.out, "%s: %d on lines no test runs; %d of the %d others tried, of which %d did not compile\n",
		plural(len(ms), "mutant"), len(bare), len(chosen), covered, c.noBuild)
	printOutcomes(a.out, "Lost: caught before, not after", c.lost)
	printOutcomes(a.out, "Gained: caught after, not before", c.gained)
	printOutcomes(a.out, "Unstable: failed a test once and then not again (flaky), on either side", c.unstable)
	if len(c.lost) > 0 {
		return errLost
	}
	return nil
}

// comparison is two suites' outcomes over the same mutants.
type comparison struct {
	before, after, noBuild int
	lost, gained, unstable []outcome
}

func compareOutcomes(before, after []outcome) comparison {
	var c comparison
	for i, b := range before {
		a := after[i]
		// Both sides build the same file, but a side with no covering test
		// does not try.
		if b.verdict == noBuild || a.verdict == noBuild {
			c.noBuild++
			continue
		}
		if b.verdict == caught {
			c.before++
		}
		if a.verdict == caught {
			c.after++
		}
		if b.verdict == unstable || a.verdict == unstable {
			c.unstable = append(c.unstable, b)
		}
		switch {
		case b.verdict == caught && a.verdict != caught:
			c.lost = append(c.lost, b)
		case b.verdict != caught && a.verdict == caught:
			c.gained = append(c.gained, a)
		}
	}
	return c
}

// productDiff names the product files that are not the same in both packages.
func productDiff(a, b goPackage) ([]string, error) {
	files := slices.Concat(a.productFiles(), b.productFiles())
	slices.Sort(files)
	var diff []string
	for _, f := range slices.Compact(files) {
		x, errX := os.ReadFile(filepath.Join(a.Dir, f)) // #nosec G304 -- a file go list names
		y, errY := os.ReadFile(filepath.Join(b.Dir, f)) // #nosec G304 -- a file go list names
		for _, err := range []error{errX, errY} {
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		if errX != nil || errY != nil || !bytes.Equal(x, y) {
			diff = append(diff, f)
		}
	}
	return diff, nil
}

// locate returns the checkout that holds dir, and dir's path inside it.
func locate(ctx context.Context, dir string) (root, rel string, err error) {
	out, err := command(ctx, dir, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", err
	}
	// git prints the path with its links resolved.
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return "", "", err
	}
	root = filepath.FromSlash(strings.TrimSpace(string(out)))
	rel, err = filepath.Rel(root, dir)
	return root, rel, err
}

// openTree returns the root of the tree name stands for: the checkout at that
// directory, or else a temporary detached worktree of that git ref, which
// remove deletes.
func (a *auditor) openTree(ctx context.Context, repo, name string) (root string, remove func() error, err error) {
	if st, err := os.Stat(name); err == nil && st.IsDir() {
		root, _, err := locate(ctx, name)
		return root, func() error { return nil }, err
	}
	out, err := command(ctx, repo, "git", "rev-parse", "--verify", "--quiet", "--end-of-options", name+"^{commit}")
	if err != nil {
		return "", nil, fmt.Errorf("-before %s is neither a directory nor a git ref: %w", name, err)
	}
	commit := strings.TrimSpace(string(out))
	// Adding and removing ignore an interrupt: half a worktree is left behind
	// otherwise. Hooks belong to people's checkouts, not to this one.
	ctx = context.WithoutCancel(ctx)
	dir := filepath.Join(a.tmp, "before")
	if _, err := command(ctx, repo, "git", "-c", "core.hooksPath=/dev/null", "worktree", "add", "--quiet", "--detach", dir, commit); err != nil {
		return "", nil, err
	}
	remove = func() error {
		_, err := command(ctx, repo, "git", "worktree", "remove", "--force", dir)
		return err
	}
	root, _, err = locate(ctx, dir)
	if err != nil {
		return "", nil, errors.Join(err, remove())
	}
	return root, remove, nil
}

func printLeftOut(w io.Writer, side string, s *suite) {
	for _, l := range s.left {
		fmt.Fprintf(w, "  left out, %s%s %s\n", side, l.test, l.reason)
	}
}

func printOutcomes(w io.Writer, title string, list []outcome) {
	if len(list) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s: %d\n", title, len(list))
	for _, o := range list {
		fmt.Fprintf(w, "  %s\n", o.mutant)
		if len(o.by) > 0 {
			fmt.Fprintf(w, "      caught by %s\n", strings.Join(o.by, ", "))
		}
	}
}
