package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// TestOpenStore_SQLiteFilesAre0600AndALooseDataDirWarns: the SQLite driver
// creates loomcycle.db with its default mode (0644 under the usual umask), and
// a data directory loomcycle did not create keeps its own mode, so on a
// shared machine another user could read every transcript (E-6). The store
// files are made 0600 after open; the directory is only warned about, since it
// may be a shared volume.
func TestOpenStore_SQLiteFilesAre0600AndALooseDataDirWarns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	cfg := &config.Config{}
	cfg.Env.DataDir = dir
	st, closeStore, err := openStore(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore()
	_ = st

	for _, name := range []string{"loomcycle.db", "loomcycle.db-wal", "loomcycle.db-shm"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if os.IsNotExist(err) && name != "loomcycle.db" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %o, want 600", name, perm)
		}
	}
	if !strings.Contains(logs.String(), "data directory is open to other users") || !strings.Contains(logs.String(), "0755") {
		t.Errorf("no warning for the 0755 data directory; logs:\n%s", logs.String())
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o755 {
		t.Errorf("openStore changed the data directory's mode to %o; it should only warn", info.Mode().Perm())
	}
}
