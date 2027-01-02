package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"
)

// Each case scripts the runs of the test binary on one mutant: the joint runs
// in order (the last repeats), and the tests that fail in their own process.
func TestCatchers_NamesTheTestsThatFailInTheirOwnProcess(t *testing.T) {
	tests := []string{"A", "B", "C"}
	pass := runResult{ok: true}
	crashed := func(status map[string]string) runResult { return runResult{status: status} }
	for name, tc := range map[string]struct {
		joint     []runResult
		failAlone []string
		limit     int
		want      verdict
		by        []string
	}{
		"all pass": {joint: []runResult{pass}, want: survived},
		"two fail": {
			joint:     []runResult{crashed(map[string]string{"A": statusFail, "B": statusPass, "C": statusFail})},
			failAlone: []string{"A", "C"}, want: caught, by: []string{"A", "C"},
		},
		"only the first is wanted": {
			joint:     []runResult{crashed(map[string]string{"A": statusFail, "B": statusPass, "C": statusFail})},
			failAlone: []string{"A", "C"}, limit: 1, want: caught, by: []string{"A"},
		},
		"B hangs, so C never ran and is innocent": {
			joint:     []runResult{crashed(map[string]string{"A": statusPass})},
			failAlone: []string{"B"}, want: caught, by: []string{"B"},
		},
		"B hangs after A failed": {
			joint:     []runResult{crashed(map[string]string{"A": statusFail})},
			failAlone: []string{"A", "B"}, want: caught, by: []string{"A", "B"},
		},
		"A passes, and its goroutine panics during B": {
			joint:     []runResult{crashed(map[string]string{"A": statusPass})},
			failAlone: []string{"A"}, want: caught, by: []string{"A"},
		},
		"a flaky test failed once": {
			joint: []runResult{crashed(map[string]string{"A": statusFail, "B": statusPass, "C": statusPass}), pass},
			want:  unstable,
		},
		"they fail only together": {
			joint: []runResult{crashed(map[string]string{"A": statusPass, "B": statusPass, "C": statusPass})},
			want:  caught, by: []string{wholePackage},
		},
	} {
		t.Run(name, func(t *testing.T) {
			joint := tc.joint
			by, v, err := catchers(tests, tc.limit, func(run []string) (runResult, error) {
				if len(run) == 1 {
					return runResult{ok: !slices.Contains(tc.failAlone, run[0])}, nil
				}
				r := joint[0]
				if len(joint) > 1 {
					joint = joint[1:]
				}
				return r, nil
			})
			if err != nil || v != tc.want || !slices.Equal(by, tc.by) {
				t.Errorf("got verdict %d by %v (%v), want %d by %v", v, by, err, tc.want, tc.by)
			}
		})
	}
}

func TestUnusable_LeavesOutTestsThatDoNotPassBothWays(t *testing.T) {
	for _, tc := range []struct {
		together string
		aloneOK  bool
		alone    string
		usable   bool
	}{
		{statusPass, true, statusPass, true},
		{"", true, statusPass, true}, // another test ended the joint run
		{statusFail, true, statusPass, false},
		{statusPass, false, statusFail, false},
		{statusFail, false, statusFail, false},
		{"", false, "", false},
		{statusSkip, true, statusSkip, false},
	} {
		if why := unusable(tc.together, tc.aloneOK, tc.alone); (why == "") != tc.usable {
			t.Errorf("unusable(%q, %v, %q) = %q, want usable %v", tc.together, tc.aloneOK, tc.alone, why, tc.usable)
		}
	}
}

func TestResultWriter_KeepsTopLevelResultsOnly(t *testing.T) {
	res := runResult{status: map[string]string{}, took: map[string]time.Duration{}}
	w := &resultWriter{res: &res}
	// In pieces, as a pipe delivers them; B printed text with no newline, and
	// D only printed something that looks like a result.
	for _, part := range []string{
		"\x16=== RUN   A\n\x16--- FA", "IL: A (1.50s)\n    \x16--- FAIL: A/sub (0.00s)\n",
		"text\x16--- PASS: B (0.00s)\n", "\x16--- SKIP: C (0.00s)\n--- FAIL: D (0.00s)\n", "\x16--- PASS: E (0.01s)",
	} {
		if _, err := io.WriteString(w, part); err != nil {
			t.Fatal(err)
		}
	}
	w.endLine()
	if got := fmt.Sprint(res.status); got != "map[A:FAIL B:PASS C:SKIP E:PASS]" {
		t.Errorf("status = %s", got)
	}
	if res.took["A"] != 1500*time.Millisecond {
		t.Errorf("A took %v, want 1.5s", res.took["A"])
	}
}

func TestSuiteCovering_PicksTestsByBlockThenFunction(t *testing.T) {
	blocks, err := parseProfile([]byte("mode: set\nex.com/p/p.go:10.2,12.10 2 1\nex.com/p/p.go:14.3,15.4 1 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	first, second := block{"p.go", 10, 2, 12, 10}, block{"p.go", 14, 3, 15, 4}
	if len(blocks) != 2 || !blocks[first] || blocks[second] {
		t.Fatalf("blocks = %v", blocks)
	}
	s := &suite{
		tests:  []string{"A", "B", "C"},
		blocks: []block{first, second},
		covers: map[string]map[block]bool{"A": {first: true}, "B": {second: true}, "C": {}},
	}
	for name, tc := range map[string]struct {
		m    mutant
		want []string
	}{
		"in a block":             {mutant{file: "p.go", line: 14, col: 5, funcStart: 9, funcEnd: 20}, []string{"B"}},
		"before a block's start": {mutant{file: "p.go", line: 10, col: 1, funcStart: 9, funcEnd: 20}, []string{"A", "B"}},
		"a case expression":      {mutant{file: "p.go", line: 13, col: 7, funcStart: 9, funcEnd: 20}, []string{"A", "B"}},
		"another function":       {mutant{file: "p.go", line: 31, col: 7, funcStart: 30, funcEnd: 40}, nil},
		"another file":           {mutant{file: "q.go", line: 14, col: 5, funcStart: 9, funcEnd: 20}, nil},
		"a package variable":     {mutant{file: "p.go", line: 3, col: 5}, []string{"A", "B", "C"}},
	} {
		if got := s.covering(tc.m); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestCompareOutcomes_SortsEachMutantByWhatChanged(t *testing.T) {
	// One mutant per pair of verdicts, before and after.
	pairs := []struct{ before, after verdict }{
		{caught, caught}, {caught, survived}, {caught, uncovered}, {caught, unstable},
		{survived, caught}, {uncovered, caught}, {survived, survived}, {unstable, survived},
		{noBuild, noBuild}, {noBuild, uncovered},
	}
	var before, after []outcome
	for i, p := range pairs {
		before = append(before, outcome{mutant: mutant{line: i}, verdict: p.before})
		after = append(after, outcome{mutant: mutant{line: i}, verdict: p.after})
	}
	c := compareOutcomes(before, after)
	index := func(list []outcome) (is []int) {
		for _, o := range list {
			is = append(is, o.line)
		}
		return is
	}
	got := fmt.Sprint(c.before, c.after, c.noBuild, index(c.lost), index(c.gained), index(c.unstable))
	if want := "4 3 2 [1 2 3] [4 5] [3 7]"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestAuditorPick_SamplesCoveredMutantsRepeatably(t *testing.T) {
	s := &suite{tests: []string{"A"}}
	var ms []mutant
	for i := range 50 {
		ms = append(ms, mutant{file: "p.go", line: i + 1}) // package-level: covered
	}
	ms = append(ms, mutant{file: "p.go", line: 99, funcStart: 98, funcEnd: 100}) // covered by none
	a := auditor{sample: 10, seed: 1}
	chosen, bare, covered := a.pick(ms, s)
	if len(chosen) != 10 || len(bare) != 1 || covered != 50 {
		t.Fatalf("chose %d of %d, %d bare, want 10 of 50 and 1", len(chosen), covered, len(bare))
	}
	again, _, _ := a.pick(ms, s)
	if !slices.Equal(chosen, again) {
		t.Error("the same seed chose other mutants")
	}
	if all, _, _ := (&auditor{}).pick(ms, s); len(all) != 50 {
		t.Errorf("sample 0 chose %d, want all 50", len(all))
	}
}

func TestForEach_ReturnsTheFirstErrorAndStops(t *testing.T) {
	boom := errors.New("boom")
	n := 0
	err := forEach(context.Background(), 1, 1000, func(_ context.Context, i int) error {
		n++
		if i == 2 {
			return boom
		}
		return nil
	})
	if !errors.Is(err, boom) || n > 5 {
		t.Errorf("err = %v after %d calls, want boom after about 3", err, n)
	}
}
