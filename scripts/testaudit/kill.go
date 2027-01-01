package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/procgroup"
)

// auditor holds the settings compare and audit share.
type auditor struct {
	out, log io.Writer
	tmp      string
	runRegex string
	sample   int
	seed     uint64
	parallel int
	timeout  time.Duration
}

// verdict is what a suite made of a mutant.
type verdict int

const (
	uncovered verdict = iota // no test runs the line
	survived                 // the tests that run it pass
	unstable                 // they failed once and then passed
	caught
	noBuild // the mutant does not compile, so it says nothing
)

type outcome struct {
	mutant
	verdict verdict
	by      []string // the tests that caught it
}

// wholePackage stands for the test's name when the tests fail together on a
// mutant but none of them does alone.
const wholePackage = "(the tests together, none alone)"

// pick splits the mutants into a sample of those some suite covers and the
// ones none does, which cost nothing to judge and are never sampled away.
func (a *auditor) pick(ms []mutant, suites ...*suite) (chosen, bare []mutant, covered int) {
	for _, m := range ms {
		if slices.ContainsFunc(suites, func(s *suite) bool { return len(s.covering(m)) > 0 }) {
			chosen = append(chosen, m)
		} else {
			bare = append(bare, m)
		}
	}
	covered = len(chosen)
	if a.sample > 0 && a.sample < covered {
		r := rand.New(rand.NewPCG(a.seed, 0)) // #nosec G404 -- a repeatable sample, not a secret
		keep := r.Perm(covered)[:a.sample]
		slices.Sort(keep)
		for i, k := range keep {
			chosen[i] = chosen[k]
		}
		chosen = chosen[:a.sample]
	}
	return chosen, bare, covered
}

// judge runs s against each mutant. limit is how many tests to name as the
// ones that caught it, 0 for all.
func (a *auditor) judge(ctx context.Context, s *suite, ms []mutant, limit int) ([]outcome, error) {
	out := make([]outcome, len(ms))
	var mu sync.Mutex
	done := 0
	err := forEach(ctx, a.parallel, len(ms), func(ctx context.Context, i int) error {
		o, err := a.judgeOne(ctx, s, ms[i], limit)
		if err != nil {
			return fmt.Errorf("%s: %w", ms[i], err)
		}
		out[i] = o
		mu.Lock()
		defer mu.Unlock()
		if done++; done%50 == 0 || done == len(ms) {
			fmt.Fprintf(a.log, "%s: %d of %d mutants\n", s.dir, done, len(ms))
		}
		return nil
	})
	return out, err
}

func (a *auditor) judgeOne(ctx context.Context, s *suite, m mutant, limit int) (outcome, error) {
	o := outcome{mutant: m}
	tests := s.covering(m)
	if len(tests) == 0 {
		return o, nil
	}
	work, err := os.MkdirTemp(a.tmp, "mutant-")
	if err != nil {
		return o, err
	}
	defer os.RemoveAll(work)
	bin := filepath.Join(work, "mutant.test")
	built, err := buildMutant(ctx, s.dir, m, work, bin)
	if err != nil {
		return o, err
	}
	if !built {
		o.verdict = noBuild
		return o, nil
	}
	o.by, o.verdict, err = catchers(tests, limit, func(tests []string) (runResult, error) {
		// A mutant that hangs costs this much for each test that hangs, so
		// the margin is small, yet wide enough for a busy machine.
		timeout := 5 * time.Second
		for _, t := range tests {
			timeout += 3 * s.alone[t]
		}
		return runTests(ctx, bin, s.dir, tests, timeout)
	})
	return o, err
}

// buildMutant builds the package's tests with m in place of the original file.
// built is false when m itself does not compile.
func buildMutant(ctx context.Context, dir string, m mutant, work, bin string) (built bool, err error) {
	original := filepath.Join(dir, m.file)
	src, err := os.ReadFile(original) // #nosec G304 -- a file go list names
	if err != nil {
		return false, err
	}
	mutated, overlay := filepath.Join(work, m.file), filepath.Join(work, "overlay.json")
	if err := os.WriteFile(mutated, m.apply(src), 0o600); err != nil {
		return false, err
	}
	replace, err := json.Marshal(map[string]map[string]string{"Replace": {original: mutated}})
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(overlay, replace, 0o600); err != nil {
		return false, err
	}
	// -s -w and -p 2: linking is most of the cost, and -parallel of these run
	// at once.
	// #nosec G204 -- fixed command; the paths are this tool's own
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-p", "2", "-ldflags=-s -w", "-overlay", overlay, "-o", bin, ".")
	cmd.Dir = dir
	procgroup.Bind(cmd)
	out, err := cmd.CombinedOutput()
	switch {
	case ctx.Err() != nil:
		return false, context.Cause(ctx)
	case err == nil:
		return true, nil
	case regexp.MustCompile(regexp.QuoteMeta(m.file) + `:\d+`).Match(out):
		return false, nil
	}
	// A full disk or a broken cache is not a verdict on the mutant.
	return false, fmt.Errorf("build: %w\n%s", err, out)
}

// catchers finds which tests fail on a mutant. It runs them together, which is
// enough when all pass. Otherwise it runs them one at a time: a panic or a hang
// ends the shared process, so only a test's own process shows whether that
// test does it, and a second failure tells a mutant from a flaky test.
func catchers(tests []string, limit int, run func([]string) (runResult, error)) ([]string, verdict, error) {
	first, err := run(tests)
	if err != nil {
		return nil, 0, err
	}
	if first.ok {
		return nil, survived, nil
	}
	// The likely ones first: reported as failed, then never finished. The
	// rest are tried only if none of those fails alone: a goroutine a passing
	// test left behind can bring the process down later.
	var failed, unfinished, rest []string
	for _, t := range tests {
		switch first.status[t] {
		case statusFail:
			failed = append(failed, t)
		case "":
			unfinished = append(unfinished, t)
		default:
			rest = append(rest, t)
		}
	}
	for _, group := range [][]string{slices.Concat(failed, unfinished), rest} {
		var by []string
		for _, t := range group {
			r, err := run([]string{t})
			if err != nil {
				return nil, 0, err
			}
			if !r.ok {
				by = append(by, t)
			}
			if limit > 0 && len(by) == limit {
				break
			}
		}
		if len(by) > 0 {
			return by, caught, nil
		}
	}
	again, err := run(tests)
	if err != nil {
		return nil, 0, err
	}
	if again.ok {
		return nil, unstable, nil
	}
	return []string{wholePackage}, caught, nil
}

// forEach calls f for 0 to n-1, parallel at a time, and stops at the first
// error.
func forEach(ctx context.Context, parallel, n int, f func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(parallel, n) {
		wg.Go(func() {
			for i := range next {
				if err := f(ctx, i); err != nil {
					cancel(err)
				}
			}
		})
	}
	for i := 0; i < n && ctx.Err() == nil; i++ {
		select {
		case next <- i:
		case <-ctx.Done():
		}
	}
	close(next)
	wg.Wait()
	return context.Cause(ctx)
}

func plural(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + one + "s"
}
