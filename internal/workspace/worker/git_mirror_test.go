package worker

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/denn-gubsky/loomcycle/internal/gitsource/gitrepo"
)

// workspace.git.mirror_idle_s (the owner's ruling, P11 PR 10): a mirror no
// workspace pins is removed once it has been idle that long; a pinned one,
// a recently used one and one an op holds are kept.
func TestSweepMirrors_RemovesOnlyAnIdleUnpinnedMirror(t *testing.T) {
	root := t.TempDir()
	w := &worker{opt: Options{Root: root, MirrorIdle: time.Hour}, log: slog.New(slog.DiscardHandler)}
	mk := func(key string, pinned bool, used time.Time) string {
		t.Helper()
		fs, done, err := w.mirrorFS(key)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		m, err := gitrepo.OpenMirror(fs)
		if err != nil {
			t.Fatal(err)
		}
		if pinned {
			if err := m.Pin("ws_0123456789abcdef01234567", "base", plumbing.NewHash("1111111111111111111111111111111111111111")); err != nil {
				t.Fatal(err)
			}
		}
		dir := filepath.Join(root, mirrorsDir, key)
		w.touchMirror(key)
		if err := os.Chtimes(filepath.Join(dir, mirrorUsedFile), used, used); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	now := time.Now()
	idle := mk("0000000000000000000000000000000a", false, now.Add(-2*time.Hour))
	pinned := mk("0000000000000000000000000000000b", true, now.Add(-2*time.Hour))
	recent := mk("0000000000000000000000000000000c", false, now.Add(-time.Minute))
	held := mk("0000000000000000000000000000000d", false, now.Add(-2*time.Hour))
	unlock := w.lockMirror("0000000000000000000000000000000d")
	w.sweepMirrors(now)
	unlock()
	for dir, want := range map[string]bool{idle: false, pinned: true, recent: true, held: true} {
		_, err := os.Stat(dir)
		if got := err == nil; got != want {
			t.Errorf("%s: kept %v, want %v", filepath.Base(dir), got, want)
		}
	}
	// With no idle bound set, nothing is collected.
	w.opt.MirrorIdle = 0
	w.sweepMirrors(now.Add(48 * time.Hour))
	if _, err := os.Stat(recent); err != nil {
		t.Fatal("a sweep with no idle bound removed a mirror")
	}
}

// RFC ID part D: a durable git workspace's park keeps its mirror pin, so the
// idle sweep never removes the mirror under a parked workspace, however long
// it waits for its user's next run.
func TestPark_KeepsAGitWorkspacesMirrorPinAndTheSweepSkipsIt(t *testing.T) {
	w, root := newTestWorker(t)
	w.log = slog.New(slog.DiscardHandler)
	w.opt.MirrorIdle = time.Hour
	const id = "ws_0123456789abcdef01234567"
	if err := os.Mkdir(filepath.Join(root, id), 0o700); err != nil {
		t.Fatal(err)
	}
	const key = "0000000000000000000000000000000e"
	fs, done, err := w.mirrorFS(key)
	if err != nil {
		t.Fatal(err)
	}
	m, err := gitrepo.OpenMirror(fs)
	if err == nil {
		err = m.Pin(id, "base", plumbing.NewHash("1111111111111111111111111111111111111111"))
	}
	done()
	if err != nil {
		t.Fatal(err)
	}
	// The marker beside the directory is what makes it a git workspace of
	// that mirror, as git_open writes it.
	if err := os.WriteFile(filepath.Join(root, id+gitMarkerSuffix), []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.touchMirror(key)
	long := time.Now().Add(-2 * time.Hour)
	dir := filepath.Join(root, mirrorsDir, key)
	if err := os.Chtimes(filepath.Join(dir, mirrorUsedFile), long, long); err != nil {
		t.Fatal(err)
	}
	mustOK(t, park(w, id), "park")
	w.sweepMirrors(time.Now().Add(48 * time.Hour))
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the sweep removed the mirror of a parked workspace: %v", err)
	}
	fs, done, err = w.mirrorFS(key)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	m, err = gitrepo.OpenMirror(fs)
	if err != nil {
		t.Fatal(err)
	}
	if pinned, err := m.Pinned(); err != nil || len(pinned) != 1 || pinned[0] != id {
		t.Fatalf("pins after the park = %v, %v; want %s", pinned, err, id)
	}
}
