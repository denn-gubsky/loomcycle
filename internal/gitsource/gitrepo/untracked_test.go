package gitrepo

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/denn-gubsky/loomcycle/internal/gitsource"
)

// diskRepo is a new repository on disk with one commit holding tracked.txt,
// and the directory it is in.
func diskRepo(t *testing.T) (*Repo, string, *clock) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := Init(osfs.New(dir, osfs.WithBoundOS()), "")
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	c := newClock()
	writeOS(t, dir, "tracked.txt", "one\n")
	commitAll(t, r, c, "first")
	return r, dir, c
}

// headFiles is HEAD's tree as path -> mode.
func headFiles(t *testing.T, r *Repo) map[string]filemode.FileMode {
	t.Helper()
	ref, err := r.repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	c, err := r.repo.CommitObject(ref.Hash())
	if err != nil {
		t.Fatal(err)
	}
	tree, err := c.Tree()
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]filemode.FileMode{}
	if err := tree.Files().ForEach(func(f *object.File) error {
		m[f.Name] = f.Mode
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return m
}

func names(m map[string]filemode.FileMode) []string {
	var out []string
	for p := range m {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func TestCommit_UntrackedStagesNewFilesWithTheTrackedChanges(t *testing.T) {
	r, dir, c := diskRepo(t)
	writeOS(t, dir, "tracked.txt", "two\n")
	writeOS(t, dir, "new.txt", "new\n")
	writeOS(t, dir, "sub/deep/new.go", "package deep\n")
	s := c.sig()
	if _, err := r.Commit(CommitOptions{Message: "add", Author: s, Committer: s, All: true, Untracked: true}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	got := names(headFiles(t, r))
	want := []string{"new.txt", "sub/deep/new.go", "tracked.txt"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("HEAD holds %v, want %v", got, want)
	}
	if st := statusMap(t, r); len(st) != 0 {
		t.Errorf("status after the commit = %v, want clean", st)
	}
}

func TestCommit_AllWithoutUntrackedLeavesNewFilesOut(t *testing.T) {
	r, dir, c := diskRepo(t)
	writeOS(t, dir, "tracked.txt", "two\n")
	writeOS(t, dir, "new.txt", "new\n")
	s := c.sig()
	if _, err := r.Commit(CommitOptions{Message: "edit", Author: s, Committer: s, All: true}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, ok := headFiles(t, r)["new.txt"]; ok {
		t.Fatal("all alone committed an untracked file")
	}
	if st := statusMap(t, r); st["new.txt"] != "??" {
		t.Errorf("new.txt status = %q, want untracked", st["new.txt"])
	}
}

func TestCommit_UntrackedWithoutAllIsRefused(t *testing.T) {
	r, dir, c := diskRepo(t)
	writeOS(t, dir, "new.txt", "new\n")
	s := c.sig()
	_, err := r.Commit(CommitOptions{Message: "x", Author: s, Committer: s, Untracked: true})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("untracked without all = %v, want ErrInvalidArgument", err)
	}
	if st := statusMap(t, r); st["new.txt"] != "??" {
		t.Errorf("new.txt status = %q, want still untracked (nothing staged)", st["new.txt"])
	}
}

func TestCommit_UntrackedSkipsEveryIgnoredFile(t *testing.T) {
	r, dir, c := diskRepo(t)
	writeOS(t, dir, ".gitignore", "*.log\n")
	writeOS(t, dir, "sub/.gitignore", "secret.txt\n")
	writeOS(t, dir, ".git/info/exclude", "# local\nbuild/\n")
	writeOS(t, dir, "keep.txt", "k\n")
	writeOS(t, dir, "app.log", "l\n")
	writeOS(t, dir, "sub/secret.txt", "s\n")
	writeOS(t, dir, "sub/ok.txt", "o\n")
	writeOS(t, dir, "build/out.bin", "b\n")
	s := c.sig()
	if _, err := r.Commit(CommitOptions{Message: "add", Author: s, Committer: s, All: true, Untracked: true}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	files := headFiles(t, r)
	for _, p := range []string{".gitignore", "sub/.gitignore", "keep.txt", "sub/ok.txt"} {
		if _, ok := files[p]; !ok {
			t.Errorf("%s was not committed; HEAD holds %v", p, names(files))
		}
	}
	for _, p := range []string{"app.log", "sub/secret.txt", "build/out.bin"} {
		if _, ok := files[p]; ok {
			t.Errorf("ignored %s was committed", p)
		}
	}
}

// A symlink to a directory outside the worktree is committed as the link
// itself; nothing it points at is read.
func TestCommit_UntrackedCommitsASymlinkAsALinkNeverItsTarget(t *testing.T) {
	r, dir, c := diskRepo(t)
	outside := t.TempDir()
	writeOS(t, outside, "secret.txt", "do not commit\n")
	if err := os.Symlink(outside, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "file-link")); err != nil {
		t.Fatal(err)
	}
	s := c.sig()
	if _, err := r.Commit(CommitOptions{Message: "links", Author: s, Committer: s, All: true, Untracked: true}); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	files := headFiles(t, r)
	for _, p := range []string{"out", "file-link"} {
		if files[p] != filemode.Symlink {
			t.Errorf("%s mode = %v, want a symlink; HEAD holds %v", p, files[p], names(files))
		}
	}
	if _, ok := files["out/secret.txt"]; ok {
		t.Fatal("a file behind a symlink out of the worktree was committed")
	}
	ref, _ := r.repo.Head()
	cm, _ := r.repo.CommitObject(ref.Hash())
	f, err := cm.File("file-link")
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := f.Contents(); body != filepath.Join(outside, "secret.txt") {
		t.Errorf("file-link holds %q, want its target's path, not its contents", body)
	}
}

func TestCommit_UntrackedOverTheByteLimitStagesNothing(t *testing.T) {
	r, dir, c := diskRepo(t)
	r.SetLimits(Limits{MaxBytes: 8})
	writeOS(t, dir, "big.txt", "more than eight bytes\n")
	s := c.sig()
	_, err := r.Commit(CommitOptions{Message: "big", Author: s, Committer: s, All: true, Untracked: true})
	if !errors.Is(err, gitsource.ErrTooLarge) {
		t.Fatalf("over the byte limit = %v, want ErrTooLarge", err)
	}
	if st := statusMap(t, r); st["big.txt"] != "??" {
		t.Errorf("big.txt status = %q, want still untracked", st["big.txt"])
	}
}

func TestCommit_UntrackedOverTheFileLimitIsRefused(t *testing.T) {
	r, dir, c := diskRepo(t)
	r.SetLimits(Limits{MaxFiles: 2})
	for _, p := range []string{"a", "b", "c"} {
		writeOS(t, dir, p, p)
	}
	s := c.sig()
	_, err := r.Commit(CommitOptions{Message: "many", Author: s, Committer: s, All: true, Untracked: true})
	if !errors.Is(err, gitsource.ErrTooLarge) {
		t.Fatalf("over the file limit = %v, want ErrTooLarge", err)
	}
}
