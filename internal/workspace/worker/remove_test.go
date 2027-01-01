package worker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// readOnlyTree makes dir hold what `chmod -R a-w` leaves: nested folders no
// one may write, one no one may even enter, each with a file. The modes are
// put back at the end so a failed test's folder can be cleaned.
func readOnlyTree(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "a", "b", "f"), 3)
	writeFile(t, filepath.Join(dir, "a", "shut", "g"), 3)
	// A name that is not UTF-8 is legal on Linux, and a command can make one.
	odd := filepath.Join(dir, "a", "odd\xff")
	if err := os.Mkdir(odd, 0o700); err == nil {
		writeFile(t, filepath.Join(odd, "h"), 3)
		chmodFor(t, odd, 0o500)
	}
	if err := os.Chmod(filepath.Join(dir, "a", "b", "f"), 0o400); err != nil {
		t.Fatal(err)
	}
	chmodFor(t, filepath.Join(dir, "a", "shut"), 0)
	chmodFor(t, filepath.Join(dir, "a", "b"), 0o500)
	chmodFor(t, filepath.Join(dir, "a"), 0o500)
	chmodFor(t, dir, 0o500)
}

func chmodFor(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o700) })
}

// outsideDir is a read-only folder beside the worker's root with a file in
// it; the returned check fails the test if a removal touched either.
func outsideDir(t *testing.T) (string, func()) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "outside")
	writeFile(t, filepath.Join(dir, "keep"), 3)
	chmodFor(t, dir, 0o500)
	return dir, func() {
		t.Helper()
		if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o500 {
			t.Errorf("the folder outside = %v, %v; want it there with mode 0500", st, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "keep")); err != nil {
			t.Errorf("the file outside: %v", err)
		}
	}
}

// RFC JO 10-F1: a command can make a folder read-only; the workspace is
// removed all the same and its slot is free, by the remove op and by the
// removal the dispatcher asks at attach. A link in it is removed as a link.
func TestRemove_AReadOnlyTreeGoesAndFreesItsSlot(t *testing.T) {
	for name, remove := range map[string]func(t *testing.T, w *worker){
		"remove op": func(t *testing.T, w *worker) {
			mustOK(t, w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: "ws1", Op: workspace.OpRemove}, nil), "remove")
		},
		"at attach": func(t *testing.T, w *worker) {
			if gone := w.removeAll([]string{"ws1"}, discardLogger()); !slices.Equal(gone, []string{"ws1"}) {
				t.Errorf("removeAll = %v, want ws1", gone)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, root := newTestWorker(t)
			w.opt.Capacity = 1
			outside, untouched := outsideDir(t)
			dir := filepath.Join(root, "ws1")
			if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			readOnlyTree(t, dir)
			open := func() answer {
				return w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: "ws2", Op: workspace.OpOpen}, nil)
			}
			if a := open(); a.class != workspace.ClassAtCapacity {
				t.Fatalf("open beside the workspace = %+v, want at_capacity", a)
			}
			remove(t, w)
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Errorf("the workspace's folder after its removal: %v", err)
			}
			mustOK(t, open(), "open in the freed slot")
			untouched()
		})
	}
}

// A removal that fails is a failure: the op is refused and the dispatcher is
// not told the workspace is gone.
func TestRemove_ThatFailsIsNotReportedGone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes from a read-only folder")
	}
	w, root := newTestWorker(t)
	chmodFor(t, root, 0o500) // ws1 itself cannot be unlinked
	if gone := w.removeAll([]string{"ws1"}, discardLogger()); len(gone) != 0 {
		t.Errorf("removeAll = %v, want none", gone)
	}
	if a := w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: "ws1", Op: workspace.OpRemove}, nil); a.class != workspace.ClassFailed {
		t.Errorf("remove = %+v, want failed", a)
	}
}

// A process still running can swap a folder for a link while the modes are
// changed. Whatever it wins, nothing outside the tree changes.
func TestRemoveDir_ALinkSwappedInIsNotFollowed(t *testing.T) {
	outside, untouched := outsideDir(t)
	for range 200 {
		base := t.TempDir()
		tree := filepath.Join(base, "tree")
		x, spare := filepath.Join(tree, "x"), filepath.Join(tree, "spare")
		writeFile(t, filepath.Join(x, "f"), 1)
		writeFile(t, filepath.Join(tree, "shut", "f"), 1)
		chmodFor(t, x, 0o500)
		chmodFor(t, filepath.Join(tree, "shut"), 0o500)
		if err := os.Symlink(outside, spare); err != nil {
			t.Fatal(err)
		}
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			tmp := filepath.Join(tree, "tmp")
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = os.Rename(x, tmp)
				_ = os.Rename(spare, x)
				_ = os.Rename(x, spare)
				_ = os.Rename(tmp, x)
			}
		}()
		_ = removeDir(tree)
		close(stop)
		<-done
		if err := removeDir(tree); err != nil {
			t.Fatalf("removing the tree once nothing runs in it: %v", err)
		}
	}
	untouched()
}

// What a killed put left in the work folder is cleaned at start even where a
// command made it read-only.
func TestCleanWork_RemovesAReadOnlyWorkFolder(t *testing.T) {
	w, root := newTestWorker(t)
	w.log = discardLogger()
	dir := filepath.Join(root, "ws1", workDir)
	readOnlyTree(t, dir)
	w.cleanWork()
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("the work folder after the start: %v", err)
	}
}
