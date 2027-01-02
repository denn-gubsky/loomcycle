package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// wantFile checks a file's whole content; "" means that it must not exist.
func wantFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if want == "" {
		if err == nil {
			t.Errorf("%s exists, holding %q", path, got)
		}
		return
	}
	if err != nil || string(got) != want {
		t.Errorf("%s holds %q (err %v), want %q", path, got, err, want)
	}
}

func writeCall(t *testing.T, path, content string) string {
	t.Helper()
	return string(mustMarshal(t, map[string]string{"path": path, "content": content}))
}

func TestWrite_TheFileHoldsExactlyTheContent(t *testing.T) {
	root := realDir(t)
	target := filepath.Join(root, "out.txt")
	// The second write is shorter: nothing of the first may survive it.
	for _, content := range []string{"OLD CONTENT THAT IS MUCH LONGER", "new"} {
		if res := execDef(t, &Write{}, globCtx(root), writeCall(t, target, content)); res.IsError {
			t.Fatalf("write %q: %s", content, res.Text)
		}
		wantFile(t, target, content)
	}
}

// A refused write must not create its target: that would be a sandbox bypass
// leaving state behind.
func TestWrite_RefusedWriteCreatesNothing(t *testing.T) {
	root, outside := realDir(t), realDir(t)
	must(t, os.Symlink(outside, filepath.Join(root, "sub")))
	for _, tc := range []struct {
		rule, path, lands string
		maxBytes          int64
		mentions          string
	}{
		{"a path above the volume", filepath.Join(outside, "anywhere.txt"), filepath.Join(outside, "anywhere.txt"), 0, "escapes the volume"},
		// The same TOCTOU shape as Read's symlink test: root/sub leads to
		// outside, so the resolved parent is not in the volume.
		{"a symlinked parent that leads outside", filepath.Join(root, "sub", "x.txt"), filepath.Join(outside, "x.txt"), 0, "leads outside the volume"},
		{"content over the size limit", filepath.Join(root, "big.txt"), filepath.Join(root, "big.txt"), 8, "exceeds"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			tool := &Write{MaxBytes: tc.maxBytes}
			wantRefused(t, execDef(t, tool, globCtx(root), writeCall(t, tc.path, strings.Repeat("x", 9))), tc.path, tc.mentions)
			wantFile(t, tc.lands, "")
		})
	}
	// RFC AH Phase 3, sandbox-by-default.
	wantCallsRefused(t, &Write{}, context.Background(), []refusedCall{
		{"no volume bound", `{"path":"/tmp/x","content":"y"}`, "no filesystem volume available"},
	})
}
