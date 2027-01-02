package workflowcheck

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestSplitTests_ProcessesOfAPartRunThatPartOnce: test-procs.sh gives process p
// of P the part I+p*N of N*P. A mistake there would drop tests, or run them
// twice, with every shard green.
func TestSplitTests_ProcessesOfAPartRunThatPartOnce(t *testing.T) {
	var names []string
	for i := range 37 {
		names = append(names, fmt.Sprintf("TestCase%02d", i))
	}
	names = append(names, "FuzzOne", "ExampleTwo")
	file := filepath.Join(t.TempDir(), "names")
	if err := os.WriteFile(file, []byte(strings.Join(names, "\n")+"\nok  \tpkg\t0.1s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	part := func(i, n int) map[string]bool {
		out, err := exec.Command("../split-tests.sh", "-names", file, fmt.Sprintf("%d/%d", i, n)).Output()
		if err != nil {
			t.Fatal(err)
		}
		rx := regexp.MustCompile(strings.TrimSpace(string(out)))
		got := map[string]bool{}
		for _, name := range names {
			if rx.MatchString(name) {
				got[name] = true
			}
		}
		return got
	}
	const parts, procs = 3, 4
	total := 0
	for i := 1; i <= parts; i++ {
		want, seen := part(i, parts), 0
		for p := range procs {
			for name := range part(i+p*parts, parts*procs) {
				seen++
				if !want[name] {
					t.Errorf("part %d/%d, process %d runs %s, which is not in the part", i, parts, p+1, name)
				}
			}
		}
		if seen != len(want) {
			t.Errorf("part %d/%d: its processes run %d tests, want %d", i, parts, seen, len(want))
		}
		total += seen
	}
	if total != len(names) {
		t.Errorf("all parts run %d tests, want %d", total, len(names))
	}
}
