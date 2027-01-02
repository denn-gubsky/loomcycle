package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const clonesFixture = `package p

import "testing"

func TestAdd_Small(t *testing.T) {
	// one and two
	got := add(1, 2)
	if got != 3 {
		t.Fatalf("add(1, 2) = %d", got)
	}
}

func TestOther(t *testing.T) {
	for _, name := range names() {
		if name == "" {
			t.Error("empty name")
		}
	}
}

func TestAdd_Large(t *testing.T) {
	got := add(1000, 2000)
	if got != 3000 {
		t.Fatalf("add(1000, 2000) = %d", got)
	}
}

func TestMain(m *testing.M) {}
`

func TestClones_GroupsTestsThatDifferInLiteralsAndComments(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"p_test.go": clonesFixture})
	var out strings.Builder
	if err := clones(&out, 0.7, []string{dir}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "p_test.go")
	want := dir + ": 3 tests, 1 groups of near copies holding 2 tests\n\n  2 near copies\n" +
		"    " + file + ":5 TestAdd_Small\n    " + file + ":21 TestAdd_Large\n"
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestGroupClones_JoinsThroughAMiddleTest(t *testing.T) {
	set := func(names ...string) map[shingle]bool {
		m := map[shingle]bool{}
		for _, n := range names {
			m[shingle{n}] = true
		}
		return m
	}
	// a and c share half; each shares more with b, which is read last.
	tests := []testBody{
		{name: "a", shingles: set("1", "2", "3")},
		{name: "c", shingles: set("2", "3", "4")},
		{name: "lone", shingles: set("9")},
		{name: "b", shingles: set("1", "2", "3", "4")},
	}
	groups := groupClones(tests, 0.7)
	if len(groups) != 1 || len(groups[0]) != 3 {
		t.Fatalf("groups = %v, want a, c and b in one", groups)
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
