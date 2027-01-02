package builtin

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// globCtx attaches a default rw volume rooted at root, the standard ctx the
// Glob tests run under (RFC AH Phase 3: file tools require a bound volume).
func globCtx(root string) context.Context {
	return ctxWith(tools.VolumeBinding{Name: "default", Root: root, Default: true})
}

// makeGlobTree builds a known structure for the Glob tests.
//
//	root/
//	  a.go
//	  b.txt
//	  src/
//	    main.go
//	    pkg/
//	      util.go
//	      data.tsx
//	  vendor/
//	    third.go
func makeGlobTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := []string{
		"a.go",
		"b.txt",
		"src/main.go",
		"src/pkg/util.go",
		"src/pkg/data.tsx",
		"vendor/third.go",
	}
	for _, p := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// The whole list is compared, so a file that should not match shows too. nil:
// the answer says that nothing matched, and is not an error.
func TestGlob_Matches(t *testing.T) {
	root := makeGlobTree(t)
	allGo := []string{"a.go", "src/main.go", "src/pkg/util.go", "vendor/third.go"}
	for _, tc := range []struct {
		rule, pattern, path string
		want                []string
	}{
		{"** crosses directories", "**/*.go", "", allGo},
		{"one segment does not recurse", "*.go", "", []string{"a.go"}},
		{"** under a directory", "src/**/*.tsx", "", []string{"src/pkg/data.tsx"}},
		{"nothing matches", "**/*.rs", "", nil},
		// exp7 R1: the matcher compares against root-relative paths, so the
		// leading "/" became an empty first segment that never matched and an
		// absolute in-root pattern silently returned "no matches".
		{"an absolute pattern inside the root", root + "/**/*.go", "", allGo},
		// It must not walk or leak files outside the root.
		{"an absolute pattern outside the root", "/etc/**/*.conf", "", nil},
		// The names are relative to path.
		{"path narrows the search", "**/*.go", "src", []string{"main.go", "pkg/util.go"}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			in := string(mustMarshal(t, map[string]string{"pattern": tc.pattern, "path": tc.path}))
			res := execDef(t, &Glob{}, globCtx(root), in)
			if res.IsError {
				t.Fatalf("refused: %s", res.Text)
			}
			if tc.want == nil {
				if !strings.HasPrefix(res.Text, "no matches") {
					t.Errorf("answer = %q, want no matches", res.Text)
				}
				return
			}
			got := strings.Fields(res.Text)
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("matched %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGlob_MtimeDescOrdering(t *testing.T) {
	root := t.TempDir()
	// Write three files with deliberate mtime gaps.
	paths := []string{"old.go", "mid.go", "new.go"}
	for _, p := range paths {
		full := filepath.Join(root, p)
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	// old.go = 2h ago, mid.go = 1h ago, new.go = now.
	if err := os.Chtimes(filepath.Join(root, "old.go"), now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(root, "mid.go"), now.Add(-1*time.Hour), now.Add(-1*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(root, "new.go"), now, now); err != nil {
		t.Fatal(err)
	}

	res := execDef(t, &Glob{}, globCtx(root), `{"pattern":"*.go"}`)
	if want := "new.go\nmid.go\nold.go\n"; res.IsError || res.Text != want {
		t.Errorf("error %v, answer %q, want the newest first: %q", res.IsError, res.Text, want)
	}
}

func TestGlob_MaxResultsTruncation(t *testing.T) {
	res := execDef(t, &Glob{MaxResults: 3}, globCtx(makeGlobTree(t)), `{"pattern":"**/*.go"}`)
	list, note, _ := strings.Cut(res.Text, "\n\n")
	if res.IsError || len(strings.Fields(list)) != 3 || note != "[truncated at max_results=3; 4 total matches]\n" {
		t.Errorf("error %v, answer %q, want 3 of the 4 files and a note that says so", res.IsError, res.Text)
	}
}

func TestGlob_Refusals(t *testing.T) {
	wantCallsRefused(t, &Glob{}, globCtx(makeGlobTree(t)), []refusedCall{
		{"a path outside the volume", `{"pattern":"*","path":"/etc"}`, "the volume"},
		// Regression: filepath.Match's ErrBadPattern was swallowed per file,
		// so this read as "no matches".
		{"an invalid pattern", `{"pattern":"[unclosed"}`, "invalid glob pattern"},
	})
	// RFC AH Phase 3: an agent bound to no volume must refuse
	// (sandbox-by-default; the legacy LOOMCYCLE_READ_ROOT jail is gone).
	wantCallsRefused(t, &Glob{}, context.Background(), []refusedCall{
		{"no volume bound", `{"pattern":"*"}`, "no filesystem volume available"},
	})
}
