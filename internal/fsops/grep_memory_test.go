package fsops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// allocated is how many bytes fn allocates in all, freed or not: a bound on it
// is a bound on what fn can hold at once.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A context as large as the file made every match keep a copy of every line:
// this 8 KiB file cost more than 1 GiB, whatever the limits were.
func TestGrep_HugeContextStaysWithinTheOutputLimit(t *testing.T) {
	root, _ := sandbox(t)
	writeFile(t, filepath.Join(root, "f.txt"), strings.Repeat("x\n", 4096))
	const limit = 16 << 20
	for name, req := range map[string]GrepRequest{
		"context":         {Context: 100000},
		"before":          {Before: 100000},
		"after":           {After: 100000},
		"one result":      {Context: 100000, HeadLimit: 1},
		"no result limit": {Context: 100000, HeadLimit: 1 << 30},
	} {
		t.Run(name, func(t *testing.T) {
			req.Pattern, req.OutputMode = "x", "content"
			var (
				out string
				err error
			)
			got := allocated(func() { out, _, err = Grep(context.Background(), root, "", req) })
			if err != nil {
				t.Fatal(err)
			}
			if got > limit {
				t.Errorf("allocated %d MiB for an 8 KiB file, want at most %d MiB", got>>20, limit>>20)
			}
			if max := 2*DefaultGrepMaxOutputBytes + 1024; len(out) > max {
				t.Errorf("output is %d bytes, want at most %d", len(out), max)
			}
		})
	}
}

// The lines of files past the limits were all kept until the walk ended.
func TestGrep_ManyMatchesStayWithinTheOutputLimit(t *testing.T) {
	root, _ := sandbox(t)
	// Few long lines, not many short ones: under -race the regexp package
	// allocates anew for many of its calls.
	body := strings.Repeat(strings.Repeat("x", 49999)+"\n", 40) // 2 MB
	for i := range 20 {
		writeFile(t, filepath.Join(root, fmt.Sprintf("f%02d.log", i)), body)
	}
	const limit = 16 << 20
	for _, mode := range []string{"content", "count", "files_with_matches"} {
		var err error
		got := allocated(func() {
			_, _, err = Grep(context.Background(), root, "", GrepRequest{Pattern: "x", OutputMode: mode, HeadLimit: 30})
		})
		if err != nil {
			t.Fatal(err)
		}
		if got > limit {
			t.Errorf("%s: allocated %d MiB for 40 MB of matches, want at most %d MiB", mode, got>>20, limit>>20)
		}
	}
}

// Context lines may each be up to 1 MiB, so a bound on their number alone is
// not a bound on their bytes.
func TestGrep_LongContextLinesStayWithinTheOutputLimit(t *testing.T) {
	root, _ := sandbox(t)
	long := strings.Repeat("x", 900<<10) + "\n"
	writeFile(t, filepath.Join(root, "f.txt"), strings.Repeat(long, 40)+"needle\n"+strings.Repeat(long, 40))
	out, n, err := Grep(context.Background(), root, "", GrepRequest{Pattern: "needle", OutputMode: "content", Context: 40})
	if err != nil || n != 1 || !strings.Contains(out, "f.txt:41:needle\n") {
		t.Fatalf("the match is missing: %d results, %v", n, err)
	}
	if len(out) > 3<<20 {
		t.Errorf("output is %d MiB, want one long line either side of the match at most", len(out)>>20)
	}
	if !strings.Contains(out, "[truncated at ") {
		t.Error("the cut context is not marked")
	}
}

func TestGrep_LowersAContextOverTheMaximumAndSaysSo(t *testing.T) {
	root, _ := sandbox(t)
	writeFile(t, filepath.Join(root, "f.txt"), strings.Repeat("a\n", 1500)+"needle\n"+strings.Repeat("b\n", 1500))
	got, _, err := Grep(context.Background(), root, "", GrepRequest{Pattern: "needle", OutputMode: "content", Context: MaxGrepContext + 1})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(got, "\n")
	if lines[0] != "f.txt-501-a" || !strings.Contains(got, "f.txt-2501-b\n") || strings.Contains(got, "f.txt-2502-") {
		t.Errorf("want lines 501 to 2501, got %q first", lines[0])
	}
	if !strings.Contains(got, "[context limited to 1000 lines") {
		t.Error("the lowered context is not reported")
	}
	got, _, err = Grep(context.Background(), root, "", GrepRequest{Pattern: "needle", OutputMode: "content", Context: MaxGrepContext})
	if err != nil || strings.Contains(got, "[context limited") {
		t.Errorf("a context at the maximum is reported as lowered (%v)", err)
	}
}

// Files are rendered as they are walked, so the walk has to follow the
// output's order: by whole path, where a.txt comes before a/b.
func TestGrep_CutResultHoldsTheFirstFilesByPath(t *testing.T) {
	root, _ := sandbox(t)
	if err := os.Mkdir(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a/b", "a.txt", "b"} {
		writeFile(t, filepath.Join(root, n), "hit\n")
	}
	got, n, err := Grep(context.Background(), root, "", GrepRequest{Pattern: "hit", HeadLimit: 2})
	if err != nil || n != 2 || !strings.HasPrefix(got, "a.txt\n"+filepath.Join("a", "b")+"\n\n[truncated") {
		t.Errorf("got %q (%d), %v", got, n, err)
	}
}

// A line over 1 MiB skips its file, also when it comes after a match that was
// already rendered.
func TestGrep_TakesBackTheMatchesOfAFileWithATooLongLine(t *testing.T) {
	root, _ := sandbox(t)
	writeFile(t, filepath.Join(root, "a.txt"), "hit\n"+strings.Repeat("x", maxGrepLine+1)+"\n")
	writeFile(t, filepath.Join(root, "b.txt"), "hit\n")
	for mode, want := range map[string]string{"content": "b.txt:1:hit\n", "count": "b.txt:1\n", "files_with_matches": "b.txt\n"} {
		got, n, err := Grep(context.Background(), root, "", GrepRequest{Pattern: "hit", OutputMode: mode})
		if err != nil || n != 1 || got != want {
			t.Errorf("%s: got %q (%d), %v, want %q", mode, got, n, err, want)
		}
	}
}

func TestGlobAndGrep_StopWhenTheContextEnds(t *testing.T) {
	root, _ := sandbox(t)
	writeFile(t, filepath.Join(root, "f.txt"), "hit\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := Grep(ctx, root, "", GrepRequest{Pattern: "hit"}); !errors.Is(err, context.Canceled) {
		t.Errorf("grep: err = %v", err)
	}
	if _, _, err := Glob(ctx, root, "", GlobRequest{Pattern: "*"}); !errors.Is(err, context.Canceled) {
		t.Errorf("glob: err = %v", err)
	}
}

// Trying every split of every `**` would not finish in a lifetime here.
func TestGlob_ManyDoubleStarsFinish(t *testing.T) {
	path := strings.Split(strings.Repeat("d/", 40)+"f.txt", "/")
	pat := strings.Split(strings.Repeat("**/d/", 20)+"nope", "/")
	if doublestarMatch(pat, path) {
		t.Error("matched a name that is not there")
	}
	pat[len(pat)-1] = "*.txt"
	if !doublestarMatch(pat, path) {
		t.Error("did not match")
	}
}

func TestGlob_DoubleStarTakesZeroOrMoreSegments(t *testing.T) {
	for _, c := range []struct {
		pat, path string
		want      bool
	}{
		{"**", "a", true},
		{"**", "a/b/c", true},
		{"**/c", "c", true},
		{"a/**", "a", true},
		{"a/**/c", "a/c", true},
		{"a/**/c", "a/c/b/c", true},
		{"**/b/**/c", "b/a/b/c", true},
		{"**/b/**/c", "a/c", false},
		{"a/**/b", "a/b/c", false},
		{"**/a/b", "a/a/b", true},
		{"a/b", "a", false},
		{"a", "a/b", false},
	} {
		if got := doublestarMatch(strings.Split(c.pat, "/"), strings.Split(c.path, "/")); got != c.want {
			t.Errorf("%s on %s = %v, want %v", c.pat, c.path, got, c.want)
		}
	}
}
