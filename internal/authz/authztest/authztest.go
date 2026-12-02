// Package authztest holds the test-binary guard that fails a package whose
// tests reach an access evaluation with no rollout mode stamped on the ctx.
package authztest

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// maxReported bounds how many distinct call stacks a failing run prints.
const maxReported = 20

// Main runs m with the unstamped-evaluation guard on and returns the exit
// code for os.Exit: m's own, or 1 when any evaluation ran without a stamped
// mode. Every production surface stamps one (authz.WithMode); an evaluation
// without one is decided under ModeOf's floor, so a new path that forgets to
// stamp would pass its tests silently. Call it from the package's TestMain.
func Main(m *testing.M) int {
	f, err := os.CreateTemp("", "authz-unstamped-*.log")
	if err != nil {
		fmt.Fprintln(os.Stderr, "authztest: cannot create the guard's file:", err)
		return 1
	}
	path := f.Name()
	_ = f.Close()
	defer func() { _ = os.Remove(path) }()
	if err := os.Setenv(authz.UnstampedLogEnv, path); err != nil {
		fmt.Fprintln(os.Stderr, "authztest:", err)
		return 1
	}
	code := m.Run()
	// #nosec G304 -- test-only package; path is the temp file created just above
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "authztest: cannot read the guard's file:", err)
		return 1
	}
	if len(b) == 0 {
		return code
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	counts := map[string]int{}
	for _, line := range lines {
		counts[line]++
	}
	stacks := make([]string, 0, len(counts))
	for s := range counts {
		stacks = append(stacks, s)
	}
	sort.Strings(stacks)
	fmt.Fprintf(os.Stderr, "authztest: %d evaluations ran with no rollout mode stamped on the ctx (%d distinct call stacks); stamp one with authz.WithMode:\n", len(lines), len(stacks))
	for i, s := range stacks {
		if i == maxReported {
			fmt.Fprintf(os.Stderr, "  ... and %d more\n", len(stacks)-maxReported)
			break
		}
		fmt.Fprintf(os.Stderr, "  %dx %s\n", counts[s], s)
	}
	if code == 0 {
		code = 1
	}
	return code
}

// AllowUnstamped turns the guard off for one test that exercises ModeOf's
// floor on purpose. It uses t.Setenv, so the test must not be parallel.
func AllowUnstamped(t *testing.T) {
	t.Helper()
	t.Setenv(authz.UnstampedLogEnv, "")
}
