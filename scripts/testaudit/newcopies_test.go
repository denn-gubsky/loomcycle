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

// longTest is a test over smallTest; other texts give a near copy of it.
func longTest(doc, name, text string) string {
	return doc + "func " + name + `(t *testing.T) {
	dir := t.TempDir()
	s, err := open(dir, "` + text + `")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := range 10 {
		if err := s.Put(key(i), value(i)); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}
	got, err := s.List("` + text + `")
	if err != nil || len(got) != 10 {
		t.Fatalf("List = %v, %v, want 10", got, err)
	}
	s.Delete(key(3))
	if n := s.Count(); n != 9 {
		t.Errorf("Count = %d, want 9", n)
	}
}

`
}

const shortTest = "(t *testing.T) {\n\trunContract(t, open(t))\n}\n\n"

func TestNewCopies_RefusesOnlyAnAddedCopyWithNoReason(t *testing.T) {
	const pkg = "package p\n\n"
	old := longTest("", "TestOld", "a")
	base := map[string]string{"p_test.go": pkg + old + "func TestShortOld" + shortTest, "q/q_test.go": "package q\n"}
	cases := []struct {
		name  string
		files map[string]string // written over base; "" deletes the file
		want  []string          // the refused tests
		says  string
	}{
		{"nothing changed", nil, nil, "0 added tests checked"},
		{"a copy in a new file, not yet in git", map[string]string{"b_test.go": pkg + longTest("// It lists b.\n", "TestCopy", "b")}, []string{"TestCopy"}, "TestCopy is 100% alike to TestOld (p_test.go:3)"},
		{"a copy in a changed file", map[string]string{"p_test.go": pkg + old + longTest("", "TestCopy", "b")}, []string{"TestCopy"}, ""},
		{"two new copies of each other", map[string]string{"q/q_test.go": "package q\n\n" + longTest("", "TestQ1", "1") + longTest("", "TestQ2", "2")}, []string{"TestQ1", "TestQ2"}, ""},
		{"a reason", map[string]string{"b_test.go": pkg + longTest("// It lists b.\n//\n// near-copy: b needs its own process\n", "TestCopy", "b")}, nil, "allowed: b_test.go TestCopy: b needs its own process"},
		{"the mark with no reason", map[string]string{"b_test.go": pkg + longTest("// near-copy:\n", "TestCopy", "b")}, []string{"TestCopy"}, ""},
		{"a test that is not alike", map[string]string{"b_test.go": pkg + "func TestNew(t *testing.T) {\n" + strings.Repeat("\tif a, b := f(t), g(); a < b { h(a) }\n\tswitch x := <-c; { case x: return; default: y++ }\n\tfor range z { w[u] |= v }\n", 2) + "}\n"}, nil, "1 added tests checked, 0 refused"},
		{"a few lines", map[string]string{"b_test.go": pkg + "func TestShortNew" + shortTest}, nil, "1 added tests checked, 0 refused"},
		{"a copy in another package", map[string]string{"q/q_test.go": "package q\n\n" + longTest("", "TestCopy", "b")}, nil, "1 added tests checked, 0 refused"},
		{"a renamed test beside a twin", map[string]string{"p_test.go": pkg + longTest("", "TestRenamed", "a")}, nil, "1 added tests checked, 0 refused"},
		{"one test deleted, two added", map[string]string{"p_test.go": pkg + longTest("", "TestA", "a") + longTest("", "TestB", "b")}, []string{"TestB"}, ""},
		{"a test moved to another file", map[string]string{"p_test.go": "", "b_test.go": pkg + old}, nil, "0 added tests checked"},
		{"a twin for another build tag", map[string]string{"b_test.go": "//go:build windows\n\n" + pkg + longTest("", "TestNew", "b"), "c_test.go": "//go:build !windows\n\n" + pkg + "func TestNew" + shortTest, "p_test.go": pkg}, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
				cmd.Dir = dir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			if err := os.Mkdir(filepath.Join(dir, "q"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFiles(t, dir, base)
			git("init", "-q")
			git("add", "p_test.go", "q/q_test.go")
			git("commit", "-q", "-m", "base")
			for name, text := range tc.files {
				if text != "" {
					writeFiles(t, dir, map[string]string{name: text})
				} else if err := os.Remove(filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(dir)

			var out strings.Builder
			err := run(context.Background(), []string{"newcopies", "-base", "HEAD"}, &out, io.Discard)
			if (len(tc.want) > 0) != errors.Is(err, errCopies) || (len(tc.want) == 0 && err != nil) {
				t.Errorf("err = %v, want a refusal: %v", err, len(tc.want) > 0)
			}
			var refused []string
			for line := range strings.Lines(out.String()) {
				if before, _, ok := strings.Cut(line, "% alike to "); ok {
					refused = append(refused, strings.Fields(before)[1])
				}
			}
			if strings.Join(refused, " ") != strings.Join(tc.want, " ") {
				t.Errorf("refused %v, want %v", refused, tc.want)
			}
			if !strings.Contains(out.String(), tc.says) {
				t.Errorf("no %q in:\n%s", tc.says, out.String())
			}
		})
	}
}
