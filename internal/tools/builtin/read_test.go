package builtin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readCall(t *testing.T, path string) string {
	t.Helper()
	return string(mustMarshal(t, map[string]string{"path": path}))
}

func TestRead_PathsOutsideTheVolumeAreRefused(t *testing.T) {
	root := realDir(t)
	secret := filepath.Join(realDir(t), "secret.txt")
	must(t, os.WriteFile(secret, []byte("CLASSIFIED"), 0o600))
	// Regression: the target's own symlinks must be resolved, not only the
	// root's. realDir keeps macOS's /var → /private/var out of this.
	link := filepath.Join(root, "link.txt")
	must(t, os.Symlink(secret, link))

	for _, tc := range []struct{ rule, path, mentions string }{
		{"a link inside that leads outside", link, "leads outside the volume"},
		{"an absolute path outside", secret, "escapes the volume"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			res := execDef(t, &Read{}, globCtx(root), readCall(t, tc.path))
			wantRefused(t, res, tc.path, tc.mentions)
			if strings.Contains(res.Text, "CLASSIFIED") {
				t.Errorf("the refusal leaks the file: %q", res.Text)
			}
		})
	}
}

// Behaviour lock for the exp7 read-path hardening (io.ReadAll over a
// LimitReader instead of a single f.Read and err.Error()=="EOF"). Not a strict
// fail-before: a single os.File.Read does not truncate a regular file in
// practice — the hardening covers short reads on FIFOs, devices and reads over
// 1 GiB.
func TestRead_ReturnsTheFileUpToTheLimit(t *testing.T) {
	root := realDir(t)
	big := strings.Repeat("ABCDEFGH", 1<<17) // 1 MiB
	for name, content := range map[string]string{"ok.txt": "hello", "big.txt": big, "empty.txt": ""} {
		must(t, os.WriteFile(filepath.Join(root, name), []byte(content), 0o600))
	}
	for _, tc := range []struct {
		rule, file string
		max        int64
		want       string
	}{
		{"a small file", "ok.txt", 0, "hello"},
		{"many pages under the limit", "big.txt", 4 << 20, big},
		{"a file over the limit is cut at it", "big.txt", 1024, big[:1024]},
		{"an empty file is not an error", "empty.txt", 4 << 20, ""},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			res := execDef(t, &Read{MaxBytes: tc.max}, globCtx(root), readCall(t, filepath.Join(root, tc.file)))
			if res.IsError || res.Text != tc.want {
				t.Errorf("error %v, %d bytes, want the first %d", res.IsError, len(res.Text), len(tc.want))
			}
		})
	}
}
