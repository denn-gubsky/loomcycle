package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/procgroup"
)

// suite is one package's tests in one tree, as they behave on unchanged code.
type suite struct {
	dir   string // the package directory; go runs here, so its own module applies
	tests []string
	left  []leftOut
	// alone is how long a test's own process took: what timeouts are built
	// from. took is what the test reported when the whole package ran.
	alone, took map[string]time.Duration
	total       time.Duration // the whole package run
	blocks      []block       // every coverage block of the package
	covers      map[string]map[block]bool
}

// leftOut is a test that cannot judge a mutant here.
type leftOut struct{ test, reason string }

// block is a coverage block: a file's base name and a line and column range.
type block struct {
	file                                 string
	startLine, startCol, endLine, endCol int
}

func (b block) holds(m mutant) bool {
	return b.file == m.file &&
		(b.startLine < m.line || b.startLine == m.line && b.startCol <= m.col) &&
		(m.line < b.endLine || m.line == b.endLine && m.col <= b.endCol)
}

// goPackage is the part of `go list -json` this tool reads.
type goPackage struct {
	Dir, ImportPath                                                       string
	GoFiles, CgoFiles, IgnoredGoFiles, CFiles, HFiles, SFiles, EmbedFiles []string
}

func listPackage(ctx context.Context, dir string) (goPackage, error) {
	var p goPackage
	out, err := command(ctx, dir, "go", "list", "-json", ".")
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(out, &p); err != nil {
		return p, fmt.Errorf("decode go list -json in %s: %w", dir, err)
	}
	return p, nil
}

// productFiles are the files that make the package, tests left out.
func (p goPackage) productFiles() []string {
	files := slices.Concat(p.GoFiles, p.CgoFiles, p.IgnoredGoFiles, p.CFiles, p.HFiles, p.SFiles, p.EmbedFiles)
	files = slices.DeleteFunc(files, func(f string) bool { return strings.HasSuffix(f, "_test.go") })
	slices.Sort(files)
	return slices.Compact(files)
}

// load builds the package's tests, runs them together and then one by one with
// coverage, and leaves out each test that does not pass both ways.
func (a *auditor) load(ctx context.Context, dir string) (*suite, error) {
	s := &suite{dir: dir, alone: map[string]time.Duration{}, covers: map[string]map[block]bool{}}
	work, err := os.MkdirTemp(a.tmp, "suite-")
	if err != nil {
		return nil, err
	}
	plain, covered := filepath.Join(work, "plain.test"), filepath.Join(work, "cover.test")
	if _, err := command(ctx, dir, "go", "test", "-c", "-o", plain, "."); err != nil {
		return nil, err
	}
	if _, err := command(ctx, dir, "go", "test", "-c", "-cover", "-covermode=set", "-o", covered, "."); err != nil {
		return nil, err
	}
	// #nosec G204 -- runs the test binary just built
	list := exec.CommandContext(ctx, plain, "-test.list", a.runRegex)
	list.Dir = dir
	out, err := list.Output()
	if err != nil {
		return nil, fmt.Errorf("list the tests of %s: %w", dir, err)
	}
	var names []string
	for _, n := range strings.Fields(string(out)) {
		if strings.HasPrefix(n, "Test") || strings.HasPrefix(n, "Fuzz") || strings.HasPrefix(n, "Example") {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no test of %s matches -run %q", dir, a.runRegex)
	}

	fmt.Fprintf(a.log, "%s: %d tests, on unchanged code\n", dir, len(names))
	start := time.Now()
	together, err := runTests(ctx, plain, dir, names, a.timeout)
	if err != nil {
		return nil, err
	}
	s.total, s.took = time.Since(start), together.took

	type aloneRun struct {
		result runResult
		took   time.Duration
		blocks map[block]bool // value: the test ran it
	}
	runs := make([]aloneRun, len(names))
	err = forEach(ctx, a.parallel, len(names), func(ctx context.Context, i int) error {
		profile := filepath.Join(work, strconv.Itoa(i)+".cov")
		start := time.Now()
		r, err := runTests(ctx, covered, dir, names[i:i+1], a.timeout, "-test.coverprofile="+profile)
		if err != nil {
			return err
		}
		runs[i] = aloneRun{result: r, took: time.Since(start)}
		if !r.ok {
			return nil // left out below; a crashed run may have no profile
		}
		data, err := os.ReadFile(profile) // #nosec G304 -- in our own temporary directory
		if err != nil {
			return err
		}
		runs[i].blocks, err = parseProfile(data)
		return err
	})
	if err != nil {
		return nil, err
	}
	for i, name := range names {
		if why := unusable(together.status[name], runs[i].result.ok, runs[i].result.status[name]); why != "" {
			s.left = append(s.left, leftOut{name, why})
			continue
		}
		s.tests = append(s.tests, name)
		s.alone[name] = runs[i].took
		ran := map[block]bool{}
		for b, hit := range runs[i].blocks {
			if hit {
				ran[b] = true
			}
		}
		s.covers[name] = ran
		if s.blocks == nil {
			for b := range runs[i].blocks {
				s.blocks = append(s.blocks, b)
			}
		}
	}
	if len(s.tests) == 0 {
		return nil, fmt.Errorf("no test of %s passes on unchanged code (%s: %s)", dir, s.left[0].test, s.left[0].reason)
	}
	if !together.ok {
		// The failing tests are out. If the rest still fail together, every
		// mutant would look caught.
		again, err := runTests(ctx, plain, dir, s.tests, a.timeout)
		if err != nil {
			return nil, err
		}
		if !again.ok {
			return nil, fmt.Errorf("the tests of %s fail on unchanged code when run together, even without the ones that fail by name; try -run", dir)
		}
	}
	return s, nil
}

// unusable says why a test cannot judge a mutant, given its status in the run
// of the whole package ("" when that run ended first) and in its own run.
func unusable(together string, aloneOK bool, alone string) string {
	switch {
	case !aloneOK && together == statusPass:
		return "passes with the others but fails alone: flaky, or needs another test to run first"
	case !aloneOK:
		return "fails on unchanged code"
	case together == statusFail:
		return "passes alone but fails with the others: flaky, or disturbed by another test"
	case alone == statusSkip || together == statusSkip:
		return "skipped here"
	case alone != statusPass:
		return "reports no result when run alone"
	}
	return ""
}

// covering returns the tests to run against m: those that ran its block. A
// place no block holds (a case expression, the rest of a statement after a
// function literal) belongs to the tests that ran any part of its function,
// and a package-level variable to all of them.
func (s *suite) covering(m mutant) []string {
	if m.funcStart == 0 {
		return s.tests
	}
	relevant := slices.DeleteFunc(slices.Clone(s.blocks), func(b block) bool { return !b.holds(m) })
	if len(relevant) == 0 {
		relevant = slices.DeleteFunc(slices.Clone(s.blocks), func(b block) bool {
			return b.file != m.file || b.startLine < m.funcStart || b.endLine > m.funcEnd
		})
	}
	var tests []string
	for _, t := range s.tests {
		if slices.ContainsFunc(relevant, func(b block) bool { return s.covers[t][b] }) {
			tests = append(tests, t)
		}
	}
	return tests
}

var profileLine = regexp.MustCompile(`(?m)^(.+):(\d+)\.(\d+),(\d+)\.(\d+) \d+ (\d+)$`)

func parseProfile(data []byte) (map[block]bool, error) {
	blocks := map[block]bool{}
	for _, m := range profileLine.FindAllSubmatch(data, -1) {
		var n [5]int
		for i := range n {
			v, err := strconv.Atoi(string(m[i+2]))
			if err != nil {
				return nil, fmt.Errorf("coverage profile line %q: %w", m[0], err)
			}
			n[i] = v
		}
		b := block{filepath.Base(string(m[1])), n[0], n[1], n[2], n[3]}
		blocks[b] = blocks[b] || n[4] > 0
	}
	return blocks, nil
}

const (
	statusPass = "PASS"
	statusFail = "FAIL"
	statusSkip = "SKIP"
)

// runResult is what one or more runs of a test binary said. A test the process
// did not finish has no status.
type runResult struct {
	ok     bool
	status map[string]string
	took   map[string]time.Duration
}

// runTests runs the named tests in one process, which the test binary itself
// ends after timeout, naming no test as failed.
func runTests(ctx context.Context, bin, dir string, tests []string, timeout time.Duration, flags ...string) (runResult, error) {
	res := runResult{ok: true, status: map[string]string{}, took: map[string]time.Duration{}}
	// Linux takes at most 128 KiB in one argument, which the names of a few
	// thousand tests exceed.
	for chunk := range slices.Chunk(tests, 1000) {
		// The process is killed a little later if it cannot end itself.
		runCtx, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
		args := append([]string{"-test.v=test2json", "-test.timeout=" + timeout.String(),
			"-test.run=^(" + strings.Join(chunk, "|") + ")$"}, flags...)
		// #nosec G204 -- bin is a test binary this tool built
		cmd := exec.CommandContext(runCtx, bin, args...)
		cmd.Dir = dir
		out := &resultWriter{res: &res}
		cmd.Stdout, cmd.Stderr = out, out
		procgroup.Bind(cmd)
		err := cmd.Run()
		cancel()
		if ctx.Err() != nil {
			return res, context.Cause(ctx)
		}
		if cmd.ProcessState == nil {
			return res, fmt.Errorf("start %s: %w", bin, err)
		}
		out.endLine()
		res.ok = res.ok && err == nil
	}
	return res, nil
}

// resultWriter keeps the top-level results in a test binary's output and drops
// the rest, which a mutant can make endless. In test2json mode the binary puts
// a 0x16 byte before each result, so text a test printed without a newline
// does not hide the one that follows it.
type resultWriter struct {
	res  *runResult
	line []byte
}

const maxLine = 64 << 10

var resultLine = regexp.MustCompile(`\x16--- (PASS|FAIL|SKIP): ([^\s/]+) \(([0-9.]+s)\)`)

func (w *resultWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, newline := bytes.Cut(p, []byte("\n"))
		// The end of a long line is what can hold a result.
		w.line = append(w.line, part...)
		if extra := len(w.line) - maxLine; extra > 0 {
			w.line = append(w.line[:0], w.line[extra:]...)
		}
		if newline {
			w.endLine()
		}
		p = rest
	}
	return n, nil
}

func (w *resultWriter) endLine() {
	if m := resultLine.FindSubmatch(w.line); m != nil {
		name := string(m[2])
		w.res.status[name] = string(m[1])
		w.res.took[name], _ = time.ParseDuration(string(m[3])) // the pattern admits only a duration
	}
	w.line = w.line[:0]
}

// command runs a tool in dir and returns its standard output.
func command(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	// #nosec G204 -- go and git, with arguments this tool makes
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	procgroup.Bind(cmd)
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = fmt.Errorf("%w\n%s", err, bytes.TrimSpace(exit.Stderr))
		}
		return nil, fmt.Errorf("%s %s in %s: %w", name, args[0], dir, err)
	}
	return out, nil
}
