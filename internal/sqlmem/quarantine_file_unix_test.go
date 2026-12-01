//go:build unix

package sqlmem

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The quarantine file holds rows an operator must inspect, so it is never
// readable by others, not even for the instant between ATTACH creating it and a
// later chmod: it is created 0600 first.
func TestCreatePrivateFile_ModeIsSetAtCreationUnderAnOpenUmask(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	p := filepath.Join(t.TempDir(), "q.leftover-1.db")
	if err := createPrivateFile(p); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("mode = %o, want 600", got)
	}
	if err := createPrivateFile(p); err == nil {
		t.Error("an existing file was accepted; a quarantine name is never reused")
	}
}
