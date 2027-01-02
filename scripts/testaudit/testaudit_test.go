package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const product = `package p

func Positive(n int) bool {
	return n > 0
}
`

const strongTests = `package p

import "testing"

func TestPositive_Zero(t *testing.T) {
	if Positive(0) {
		t.Fatal("0 is not positive")
	}
}

func TestPositive_One(t *testing.T) {
	if !Positive(1) {
		t.Fatal("1 is positive")
	}
}

func TestAlwaysFails(t *testing.T) { t.Fatal("broken before any mutant") }
`

// The whole way through, on a module of its own: a weakened copy of the tests
// is compared with the commit before it.
func TestCompare_ReportsTheMutantAWeakerTestLoses(t *testing.T) {
	if testing.Short() {
		t.Skip("builds test binaries")
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	writeFiles(t, dir, map[string]string{"go.mod": "module example.com/p\n\ngo 1.27\n", "p.go": product, "p_test.go": strongTests})
	git("init", "-q")
	git("add", "go.mod", "p.go", "p_test.go")
	git("commit", "-q", "-m", "strong")

	writeFiles(t, dir, map[string]string{"p_test.go": strings.Replace(strongTests, "Positive(0)", "Positive(-1)", 1)})
	var out strings.Builder
	err := run(context.Background(), []string{"compare", "-before", "HEAD", dir}, &out, io.Discard)
	if !errors.Is(err, errLost) {
		t.Fatalf("err = %v, want errLost\n%s", err, out.String())
	}
	for _, want := range []string{
		"Lost: caught before, not after: 1\n  p.go:4:11 > to >=: return n > 0\n      caught by TestPositive_Zero\n",
		"left out, after: TestAlwaysFails fails on unchanged code\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}
	if list := git("worktree", "list"); strings.Count(list, "\n") != 1 {
		t.Errorf("the temporary worktree is still there:\n%s", list)
	}

	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte(product+"\nvar x = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = run(context.Background(), []string{"compare", "-before", "HEAD", dir}, &out, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "differs between the two trees (p.go)") {
		t.Errorf("with changed product code: %v, want a refusal naming p.go", err)
	}
}
