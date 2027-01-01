package worker

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/denn-gubsky/loomcycle/internal/gitsource/gitrepo"
)

const pinTestMirror = "0000000000000000000000000000000e"

// pinnedWorkspace makes id a git workspace of pinTestMirror as git_open
// leaves one: its directory, its pin, and the marker naming the mirror.
func pinnedWorkspace(t *testing.T, w *worker, id string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(w.opt.Root, id), 0o700); err != nil {
		t.Fatal(err)
	}
	fs, done, err := w.mirrorFS(pinTestMirror)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	m, err := gitrepo.OpenMirror(fs)
	if err == nil {
		err = m.Pin(id, "base", plumbing.NewHash("1111111111111111111111111111111111111111"))
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.opt.Root, id+gitMarkerSuffix), []byte(pinTestMirror+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func pinsOf(t *testing.T, w *worker) []string {
	t.Helper()
	fs, done, err := w.lockedMirrorFS(pinTestMirror)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	m, err := gitrepo.OpenMirror(fs)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := m.Pinned()
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// RFC JO 10-F8: a git workspace released while its worker was away loses its
// pins with the removal asked at the next attach, and only its own.
func TestRemoveAll_DropsAGitWorkspacesPins(t *testing.T) {
	w, root := newTestWorker(t)
	pinnedWorkspace(t, w, "ws2")
	pinnedWorkspace(t, w, "ws3")
	if gone := w.removeAll([]string{"ws2"}, discardLogger()); !slices.Equal(gone, []string{"ws2"}) {
		t.Fatalf("removeAll = %v, want ws2", gone)
	}
	if got := pinsOf(t, w); !slices.Equal(got, []string{"ws3"}) {
		t.Errorf("pins after the removal = %v, want ws3's only", got)
	}
	if _, err := os.Lstat(filepath.Join(root, "ws2"+gitMarkerSuffix)); !os.IsNotExist(err) {
		t.Errorf("the marker after the removal: %v", err)
	}
}

// The removal at attach runs where the heartbeats are sent: a mirror another
// op holds must not hold it up, and the pins go once the mirror is free.
func TestRemoveAll_DoesNotWaitForABusyMirror(t *testing.T) {
	w, _ := newTestWorker(t)
	pinnedWorkspace(t, w, "ws2")
	unlock := w.lockMirror(pinTestMirror)
	// Waiting would never return: this goroutine holds the mirror.
	if gone := w.removeAll([]string{"ws2"}, discardLogger()); !slices.Equal(gone, []string{"ws2"}) {
		t.Errorf("removeAll = %v, want ws2", gone)
	}
	unlock()
	waitFor(t, "the pins to go", func() bool { return len(pinsOf(t, w)) == 0 })
}
