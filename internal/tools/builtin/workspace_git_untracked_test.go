package builtin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// headTree is `git ls-tree -r HEAD` in dir: one "mode type hash\tpath" line
// per file.
func headTree(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "ls-tree", "-r", "HEAD")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git ls-tree: %v\n%s", err, b)
	}
	return string(b)
}

func treeHas(tree, path string) bool {
	for _, line := range strings.Split(tree, "\n") {
		if _, p, ok := strings.Cut(line, "\t"); ok && p == path {
			return true
		}
	}
	return false
}

func TestWorkspaceGitLocal_CommitUntrackedStagesNewFilesButNotIgnoredOnes(t *testing.T) {
	forge := newWSForge(t)
	f, ctx := gitLocalRun(t, forge)
	f.mustOK(t, ctx, `{"op":"write","name":"app","path":".gitignore","content":"*.log\n"}`)
	// write makes no folder; a new folder is what git add -A must pick up too.
	if err := os.MkdirAll(filepath.Join(gitWSDir(t, f, ctx, "app"), "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.mustOK(t, ctx, `{"op":"write","name":"app","path":"src/new.go","content":"package src\n"}`)
	f.mustOK(t, ctx, `{"op":"write","name":"app","path":"run.log","content":"noise\n"}`)
	f.mustOK(t, ctx, `{"op":"git_commit","name":"app","message":"new files","all":true,"untracked":true}`)
	tree := headTree(t, gitWSDir(t, f, ctx, "app"))
	for _, p := range []string{".gitignore", "src/new.go"} {
		if !treeHas(tree, p) {
			t.Errorf("%s was not committed; HEAD:\n%s", p, tree)
		}
	}
	if treeHas(tree, "run.log") {
		t.Errorf("ignored run.log was committed; HEAD:\n%s", tree)
	}
}

func TestWorkspaceGitLocal_CommitAllAloneLeavesNewFilesOut(t *testing.T) {
	forge := newWSForge(t)
	f, ctx := gitLocalRun(t, forge)
	f.mustOK(t, ctx, `{"op":"write","name":"app","path":"README.md","content":"changed\n"}`)
	f.mustOK(t, ctx, `{"op":"write","name":"app","path":"new.txt","content":"new\n"}`)
	f.mustOK(t, ctx, `{"op":"git_commit","name":"app","message":"tracked only","all":true}`)
	if tree := headTree(t, gitWSDir(t, f, ctx, "app")); treeHas(tree, "new.txt") {
		t.Fatalf("all alone committed an untracked file; HEAD:\n%s", tree)
	}
}

func TestWorkspaceGitLocal_CommitUntrackedWithoutAllIsRefused(t *testing.T) {
	forge := newWSForge(t)
	f, ctx := gitLocalRun(t, forge)
	res := f.call(t, ctx, `{"op":"git_commit","name":"app","message":"x","untracked":true}`)
	if refusalClass(res) != "invalid_argument" || !strings.Contains(res.Text, "all") {
		t.Fatalf("untracked without all = %s, want invalid_argument naming all", res.Text)
	}
}

// A symlink to a directory outside the workspace is committed as the link;
// nothing behind it is read into the repository.
func TestWorkspaceGitLocal_CommitUntrackedNeverFollowsASymlinkOut(t *testing.T) {
	forge := newWSForge(t)
	f, ctx := gitLocalRun(t, forge)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := gitWSDir(t, f, ctx, "app")
	if err := os.Symlink(outside, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	f.mustOK(t, ctx, `{"op":"git_commit","name":"app","message":"link","all":true,"untracked":true}`)
	tree := headTree(t, dir)
	if treeHas(tree, "out/secret.txt") {
		t.Fatalf("a file behind a symlink out of the workspace was committed; HEAD:\n%s", tree)
	}
	if !strings.Contains(tree, "120000 blob") || !treeHas(tree, "out") {
		t.Fatalf("the link was not committed as a link; HEAD:\n%s", tree)
	}
}

// A worker whose protocol predates the flag would drop it and commit
// without the new files: the commit is refused before anything is sent.
func TestWorkspaceGitLocal_CommitUntrackedIsRefusedOnAnOldWorker(t *testing.T) {
	forge := newWSForge(t)
	f, ctx := gitLocalRun(t, forge)
	old := f.h.AttachBareWorkerAt("old", nil, workspace.UntrackedProtocolVersion-1)
	f.tool.Manager = lifecycle.New(f.h.D, movedStore{f.st, old}, lifecycle.Limits{MaxPerRun: 4}, nil)
	res := f.call(t, ctx, `{"op":"git_commit","name":"app","message":"x","all":true,"untracked":true}`)
	if refusalClass(res) != workspace.ClassProtocolTooOld || !strings.Contains(res.Text, "untracked") {
		t.Fatalf("an untracked commit on an old worker = %s, want %s naming untracked", res.Text, workspace.ClassProtocolTooOld)
	}
}
