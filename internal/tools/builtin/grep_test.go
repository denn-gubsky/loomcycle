package builtin

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// grepCtx attaches a default rw volume rooted at root, the standard ctx the
// Grep tests run under (RFC AH Phase 3: file tools require a bound volume).
func grepCtx(root string) context.Context {
	return ctxWith(tools.VolumeBinding{Name: "default", Root: root, Default: true})
}

// makeGrepTree builds a small sandbox with a known structure for the
// Grep tests. Returns the root path; t.TempDir handles cleanup.
//
//	root/
//	  a.go     — contains "func main"
//	  b.go     — contains "TODO: refactor"
//	  c.txt    — contains "hello world"
//	  sub/
//	    d.go   — contains "func main" + "func init"
//	    bin    — binary (NUL byte at start)
func makeGrepTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"a.go":     "package x\n\nfunc main() {}\n",
		"b.go":     "package y\n// TODO: refactor\n",
		"c.txt":    "hello world\nsecond line\n",
		"sub/d.go": "package z\n\nfunc main() {}\nfunc init() {}\n",
	}
	for path, content := range files {
		p := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Binary file.
	if err := os.WriteFile(filepath.Join(root, "sub", "bin"), []byte{0, 1, 2, 3}, 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

const grepNothing = "no matches — the search completed successfully and the pattern was not found\n"

// The whole answer is compared, so a file that should not match shows too.
func TestGrep_Answers(t *testing.T) {
	ctx := grepCtx(makeGrepTree(t))
	for _, tc := range []struct{ rule, call, want string }{
		{"the files that match, by default", `{"pattern":"func main"}`, "a.go\nsub/d.go\n"},
		// Not an error: the search ran.
		{"no match says so", `{"pattern":"this-pattern-matches-nothing"}`, grepNothing},
		// sub/bin is the one file "." leaves out.
		{"a binary file is skipped", `{"pattern":"."}`, "a.go\nb.go\nc.txt\nsub/d.go\n"},

		{"case counts by default", `{"pattern":"todo"}`, grepNothing},
		{"case_insensitive false", `{"pattern":"TODO","case_insensitive":false}`, "b.go\n"},
		{"case_insensitive true", `{"pattern":"todo","case_insensitive":true}`, "b.go\n"},

		{"glob leaves the other files out", `{"pattern":"hello","glob":"*.go"}`, grepNothing},
		{"glob keeps the files it matches", `{"pattern":"hello","glob":"*.txt"}`, "c.txt\n"},

		{"content carries the line numbers", `{"pattern":"func main","output_mode":"content"}`,
			"a.go:3:func main() {}\nsub/d.go:3:func main() {}\n"},
		// a.go ends at line 3, so only sub/d.go has a line after the match.
		{"-C adds the lines around a match", `{"pattern":"func main","output_mode":"content","-C":1}`,
			"a.go-2-\na.go:3:func main() {}\nsub/d.go-2-\nsub/d.go:3:func main() {}\nsub/d.go-4-func init() {}\n"},
		{"count is per file", `{"pattern":"func","output_mode":"count"}`, "a.go:1\nsub/d.go:2\n"},

		{"head_limit cuts and says so", `{"pattern":".","head_limit":3}`,
			"a.go\nb.go\nc.txt\n\n[truncated at head_limit=3 or max_bytes=262144]\n"},
		// Regression: a check after each write took the last result in bounds
		// for one past them.
		{"head_limit equal to the results cuts nothing", `{"pattern":".","head_limit":4}`, "a.go\nb.go\nc.txt\nsub/d.go\n"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			if res := execDef(t, &Grep{}, ctx, tc.call); res.IsError || res.Text != tc.want {
				t.Errorf("error %v, answer %q, want %q", res.IsError, res.Text, tc.want)
			}
		})
	}
}

func TestGrep_Refusals(t *testing.T) {
	wantCallsRefused(t, &Grep{}, grepCtx(makeGrepTree(t)), []refusedCall{
		{"an invalid regex", `{"pattern":"["}`, "invalid regex"},
		{"an invalid glob", `{"pattern":"x","glob":"[unclosed"}`, "invalid glob pattern"},
		{"a path outside the volume", `{"pattern":"x","path":"/etc"}`, "the volume"},
	})
	// RFC AH Phase 3: an agent bound to no volume must refuse
	// (sandbox-by-default; the legacy LOOMCYCLE_READ_ROOT jail is gone).
	wantCallsRefused(t, &Grep{}, context.Background(), []refusedCall{
		{"no volume bound", `{"pattern":"x"}`, "no filesystem volume available"},
	})
}
